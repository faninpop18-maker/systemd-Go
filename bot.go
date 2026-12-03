package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
)

const commandPrefix = "!"

// Права доступа к событиям (Gateway Intents). Числа вместо констант библиотеки, чтобы сборка
// не зависела от переименований: guilds, guild members, guild messages, direct messages, message content.
const botIntents = 1<<0 | 1<<1 | 1<<9 | 1<<12 | 1<<15

type moduleEntry struct {
	name    string
	factory func(cfg *Config) Module
	mod     Module
	running bool
}

type namedModule struct {
	name string
	mod  Module
}

type Bot struct {
	cfg     *Config
	session *discordgo.Session
	sup     *Supervisor

	mu      sync.RWMutex
	entries map[string]*moduleEntry
	order   []string
	owners  map[string]bool
	botID   string

	ready     chan struct{}
	readyOnce sync.Once
	stopOnce  sync.Once
}

func NewBot(cfg *Config) *Bot {
	b := &Bot{
		cfg:     cfg,
		entries: map[string]*moduleEntry{},
		owners:  map[string]bool{},
		ready:   make(chan struct{}),
	}
	for id := range cfg.OwnerIDs {
		b.owners[id] = true
	}
	b.sup = NewSupervisor(b)
	return b
}

// ---------- реестр модулей (реализует ModuleController) ----------

func (b *Bot) Register(name string, factory func(cfg *Config) Module) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries[name] = &moduleEntry{name: name, factory: factory}
	b.order = append(b.order, name)
}

func (b *Bot) ModuleNames() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return append([]string(nil), b.order...)
}

func (b *Bot) IsKnown(name string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	_, ok := b.entries[name]
	return ok
}

// StartModule создаёт НОВЫЙ экземпляр модуля (состояние сбрасывается, как при перезагрузке кога).
func (b *Bot) StartModule(name string) error {
	b.mu.RLock()
	e := b.entries[name]
	b.mu.RUnlock()
	if e == nil {
		return fmt.Errorf("неизвестный модуль %q", name)
	}
	b.StopModule(name)

	m := e.factory(b.cfg)
	if err := m.Start(b); err != nil {
		m.Stop() // остановить то, что успело запуститься
		return err
	}
	b.mu.Lock()
	e.mod = m
	e.running = true
	b.mu.Unlock()
	return nil
}

func (b *Bot) StopModule(name string) {
	b.mu.Lock()
	var m Module
	if e := b.entries[name]; e != nil && e.running {
		m = e.mod
		e.mod = nil
		e.running = false
	}
	b.mu.Unlock()
	if m != nil {
		m.Stop()
	}
}

func (b *Bot) runningModules() []namedModule {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var out []namedModule
	for _, name := range b.order {
		if e := b.entries[name]; e != nil && e.running {
			out = append(out, namedModule{name: name, mod: e.mod})
		}
	}
	return out
}

// ---------- состояние ----------

func (b *Bot) BotID() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.botID
}

// Ready закрывается после первого подключения к Discord.
func (b *Bot) Ready() <-chan struct{} { return b.ready }

func (b *Bot) isOwner(userID string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.owners[userID]
}

// ---------- запуск ----------

func isAuthError(err error) bool {
	s := err.Error()
	return strings.Contains(s, "4004") || strings.Contains(s, "401") || strings.Contains(s, "Authentication failed")
}

func (b *Bot) Run(ctx context.Context) error {
	s, err := discordgo.New("Bot " + b.cfg.Token)
	if err != nil {
		return err
	}
	s.Identify.Intents = discordgo.Intent(botIntents)
	s.State.MaxMessageCount = 0 // кэш сообщений боту не нужен
	s.AddHandler(b.onReady)
	s.AddHandler(b.onMessageCreate)
	s.AddHandler(b.onGuildMemberAdd)
	b.session = s

	for _, name := range b.ModuleNames() {
		if err := b.StartModule(name); err != nil {
			slog.Error("[SYSTEMD] Ошибка запуска сервиса", "module", name, "err", err)
		} else {
			slog.Info("[SYSTEMD] Сервис запущен", "module", name)
		}
	}

	const maxRetries = 10
	for attempt := 1; ; attempt++ {
		err = s.Open()
		if err == nil {
			break
		}
		if isAuthError(err) {
			return fmt.Errorf("неверный токен бота: %w", err)
		}
		slog.Error("[SYSTEMD] Сбой сети/бота", "attempt", attempt, "max", maxRetries, "err", err)
		if attempt >= maxRetries {
			return err
		}
		select {
		case <-ctx.Done():
			b.Shutdown()
			return nil
		case <-time.After(5 * time.Second):
		}
	}

	<-ctx.Done()
	b.Shutdown()
	return nil
}

// Shutdown останавливает модули и закрывает соединение (идемпотентно).
func (b *Bot) Shutdown() {
	b.stopOnce.Do(func() {
		for _, name := range b.ModuleNames() {
			b.StopModule(name)
		}
		if b.session != nil {
			_ = b.session.Close()
		}
	})
}

// ---------- события ----------

func (b *Bot) onReady(s *discordgo.Session, r *discordgo.Ready) {
	b.mu.Lock()
	b.botID = r.User.ID
	b.mu.Unlock()
	slog.Info("[SYSTEMD] Бот успешно запущен и готов к работе!", "user", r.User.Username, "id", r.User.ID)
	b.readyOnce.Do(func() { close(b.ready) })
	go b.loadAppOwner()
}

// loadAppOwner добавляет владельца приложения в список владельцев бота. Для ботов, принадлежащих
// команде, нужно задать OWNER_IDS вручную.
func (b *Bot) loadAppOwner() {
	app, err := b.session.Application("@me")
	if err != nil {
		slog.Warn("Не удалось получить владельца приложения (задай OWNER_IDS в .env)", "err", err)
		return
	}
	if app == nil || app.Owner == nil {
		return
	}
	b.mu.Lock()
	b.owners[app.Owner.ID] = true
	b.mu.Unlock()
	slog.Info("Владелец бота определён", "owner", app.Owner.Username)
}

func (b *Bot) onMessageCreate(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m.Author == nil || m.Author.Bot {
		return
	}
	if strings.HasPrefix(m.Content, commandPrefix) {
		b.tryCommand(m)
	}
	for _, nm := range b.runningModules() {
		h, ok := nm.mod.(MessageHandler)
		if !ok {
			continue
		}
		name := nm.name
		b.safeGo(name, func() { h.OnMessage(b, m) })
	}
}

func (b *Bot) onGuildMemberAdd(s *discordgo.Session, m *discordgo.GuildMemberAdd) {
	for _, nm := range b.runningModules() {
		h, ok := nm.mod.(MemberJoinHandler)
		if !ok {
			continue
		}
		name := nm.name
		b.safeGo(name, func() { h.OnMemberJoin(b, m) })
	}
}

// safeGo запускает fn в горутине; паника не роняет процесс, а уходит в supervisor.
func (b *Bot) safeGo(module string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				pe := &panicError{Value: r, Stack: debug.Stack()}
				slog.Error("Паника в обработчике", "module", module, "panic", fmt.Sprint(r), "stack", string(pe.Stack))
				b.sup.HandleError(module, pe)
			}
		}()
		fn()
	}()
}

// ---------- отправка сообщений ----------

const maxMessageChunk = 1900

// Send отправляет текст (при необходимости несколькими сообщениями), экранируя массовые упоминания.
func (b *Bot) Send(channelID, text string) error {
	for _, chunk := range chunkRunes(sanitizeMentions(text), maxMessageChunk) {
		if _, err := b.session.ChannelMessageSend(channelID, chunk); err != nil {
			return err
		}
	}
	return nil
}

// Reply отвечает на сообщение; если reply невозможен (код 50035), шлёт обычным сообщением.
func (b *Bot) Reply(m *discordgo.MessageCreate, text string) error {
	for i, chunk := range chunkRunes(sanitizeMentions(text), maxMessageChunk) {
		var err error
		if i == 0 {
			_, err = b.session.ChannelMessageSendReply(m.ChannelID, chunk, m.Reference())
			if err != nil && restCode(err) == 50035 {
				_, err = b.session.ChannelMessageSend(m.ChannelID, chunk)
			}
		} else {
			_, err = b.session.ChannelMessageSend(m.ChannelID, chunk)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// StartTyping показывает «печатает…», пока не вызвана возвращённая функция.
func (b *Bot) StartTyping(channelID string) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(8 * time.Second)
		defer t.Stop()
		_ = b.session.ChannelTyping(channelID)
		for {
			select {
			case <-done:
				return
			case <-t.C:
				_ = b.session.ChannelTyping(channelID)
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// ---------- команды ----------

func (b *Bot) builtinCommands() []*Command {
	return []*Command{
		{Name: "reload", Usage: "[модуль]", OwnerOnly: true, Handler: b.cmdReload},
		{Name: "revive", Usage: "<модуль>", OwnerOnly: true, Handler: b.cmdRevive},
		{Name: "restart", Usage: "", OwnerOnly: true, Handler: b.cmdRestart},
	}
}

// findCommand ищет сначала встроенные команды, затем команды работающих модулей.
// Возвращает команду и имя «владельца» для supervisor.
func (b *Bot) findCommand(name string) (*Command, string) {
	for _, c := range b.builtinCommands() {
		if c.Name == name {
			return c, "core"
		}
	}
	for _, nm := range b.runningModules() {
		p, ok := nm.mod.(CommandProvider)
		if !ok {
			continue
		}
		for _, c := range p.Commands() {
			if c.Name == name {
				return c, nm.name
			}
		}
	}
	return nil, ""
}

func (b *Bot) tryCommand(m *discordgo.MessageCreate) {
	name, args := splitFirstWord(strings.TrimPrefix(m.Content, commandPrefix))
	if name == "" {
		return
	}
	cmd, owner := b.findCommand(strings.ToLower(name))
	if cmd == nil {
		return // не команда ("!ai ..." и т.п.): отвечать нельзя
	}
	b.safeGo(owner, func() { b.runCommand(cmd, owner, m, args) })
}

func (b *Bot) runCommand(cmd *Command, owner string, m *discordgo.MessageCreate, args string) {
	reply := func(text string) {
		if err := b.Reply(m, text); err != nil {
			slog.Warn("Не удалось ответить на команду", "cmd", cmd.Name, "err", err)
		}
	}
	if cmd.GuildOnly && m.GuildID == "" {
		reply("Эта команда работает только на сервере.")
		return
	}
	if cmd.OwnerOnly && !b.isOwner(m.Author.ID) {
		reply("Недостаточно прав.")
		return
	}
	if cmd.NeedPerms != 0 {
		g, err := getGuild(b.session, m.GuildID)
		if err != nil {
			slog.Error("Не удалось получить данные сервера", "err", err)
			reply("Не смог получить данные сервера, подробности в логах бота.")
			return
		}
		var roles []string
		if m.Member != nil {
			roles = m.Member.Roles
		}
		if guildPerms(g, m.Author.ID, roles)&cmd.NeedPerms == 0 {
			reply("Недостаточно прав.")
			return
		}
	}

	c := &CmdContext{Bot: b, S: b.session, M: m, Args: args, Cmd: cmd}
	err := cmd.Handler(c)
	if err == nil {
		return
	}
	var ue *UserError
	if errors.As(err, &ue) {
		reply(ue.Msg)
		return
	}
	// Пользователь ВСЕГДА получает ответ; supervisor уведомляется дополнительно, а не вместо.
	slog.Error("Ошибка команды", "cmd", cmd.Name, "module", owner, "err", err)
	reply("Ошибка при выполнении команды, подробности в логах бота.")
	b.sup.HandleError(owner, err)
}

func cleanModuleName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, ".service", "")
	s = strings.ReplaceAll(s, "cogs.", "")
	s = strings.ReplaceAll(s, ".py", "")
	return s
}

func (b *Bot) cmdReload(c *CmdContext) error {
	name := cleanModuleName(c.Args)
	if name == "" {
		var ok, failed, skipped []string
		for _, n := range b.ModuleNames() {
			switch {
			case b.sup.IsQuarantined(n):
				skipped = append(skipped, n)
			case b.sup.Reload(n, "manual_reload", true):
				ok = append(ok, n)
			default:
				failed = append(failed, n)
			}
		}
		parts := []string{fmt.Sprintf("Запущено: %d.", len(ok))}
		if len(failed) > 0 {
			parts = append(parts, "Не загрузились: `"+strings.Join(failed, "`, `")+"` (подробности в логе).")
		}
		if len(skipped) > 0 {
			parts = append(parts, "В карантине: `"+strings.Join(skipped, "`, `")+"` (вернуть: `!revive имя`).")
		}
		return b.Reply(c.M, strings.Join(parts, " "))
	}
	if !b.IsKnown(name) {
		return &UserError{Msg: fmt.Sprintf("Неизвестный сервис `%s`. Доступны: %s.", name, strings.Join(b.ModuleNames(), ", "))}
	}
	if b.sup.Reload(name, "manual_reload", true) {
		return b.Reply(c.M, fmt.Sprintf("Сервис `%s.service` успешно перезапущен.", name))
	}
	return b.Reply(c.M, fmt.Sprintf("Не удалось перезапустить `%s.service` (модуль в карантине, ожидает backoff или упал при запуске: смотри лог).", name))
}

func (b *Bot) cmdRevive(c *CmdContext) error {
	name := cleanModuleName(c.Args)
	if name == "" {
		return usageError(c)
	}
	if !b.IsKnown(name) {
		return &UserError{Msg: fmt.Sprintf("Неизвестный сервис `%s`. Доступны: %s.", name, strings.Join(b.ModuleNames(), ", "))}
	}
	b.sup.Revive(name)
	if b.sup.Reload(name, "manual_revive", true) {
		return b.Reply(c.M, fmt.Sprintf("Сервис `%s.service` выведен из карантина и запущен.", name))
	}
	return b.Reply(c.M, fmt.Sprintf("Не удалось запустить `%s.service` после вывода из карантина (смотри лог).", name))
}

// cmdRestart перезапускает процесс: syscall.Exec заменяет образ процесса (Linux/macOS), запасной
// путь — запуск нового процесса и выход (Windows и случаи, когда Exec не удался).
func (b *Bot) cmdRestart(c *CmdContext) error {
	if err := b.Reply(c.M, "Перезапускаю процесс бота..."); err != nil {
		slog.Warn("Не удалось отправить сообщение о перезапуске", "err", err)
	}
	b.Shutdown()

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// Если бинарник заменили, пока бот работал (залили новый билд), Linux добавляет к пути
	// " (deleted)": без этого !restart после обновления не нашёл бы файл.
	exe = strings.TrimSuffix(exe, " (deleted)")
	slog.Info("[SYSTEMD] Перезапуск процесса", "exe", exe)
	execErr := syscall.Exec(exe, os.Args, os.Environ())
	slog.Warn("syscall.Exec не удался, запускаю новый процесс", "err", execErr)

	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
