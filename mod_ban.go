package main

import (
	"fmt"
	"log/slog"

	"github.com/bwmarrin/discordgo"
)

const defaultBanReason = "причина не указана"

type banModule struct {
	log *slog.Logger
}

func newBanModule(cfg *Config) Module {
	return &banModule{log: slog.Default().With("module", "ban")}
}

func (bm *banModule) Name() string       { return "ban" }
func (bm *banModule) Start(b *Bot) error { return nil }
func (bm *banModule) Stop()              {}

func (bm *banModule) Commands() []*Command {
	return []*Command{
		{Name: "ban", Usage: "<участник> [причина]", GuildOnly: true, NeedPerms: discordgo.PermissionBanMembers, Handler: bm.cmdBan},
		{Name: "unban", Usage: "<ID пользователя> [причина]", GuildOnly: true, NeedPerms: discordgo.PermissionBanMembers, Handler: bm.cmdUnban},
	}
}

// tryDM: ЛС могут быть закрыты — это не ошибка. Возвращает true, если сообщение доставлено.
func tryDM(s *discordgo.Session, userID, text string) bool {
	ch, err := s.UserChannelCreate(userID)
	if err != nil || ch == nil {
		return false
	}
	if _, err := s.ChannelMessageSend(ch.ID, text); err != nil {
		return false
	}
	return true
}

func (bm *banModule) cmdBan(c *CmdContext) error {
	b, s, m := c.Bot, c.S, c.M

	idArg, reason := splitFirstWord(c.Args)
	if idArg == "" {
		return usageError(c)
	}
	targetID, ok := parseUserID(idArg)
	if !ok {
		return &UserError{Msg: "Не смог разобрать участника: укажи @упоминание или числовой ID."}
	}
	if reason == "" {
		reason = defaultBanReason
	}

	guild, err := getGuild(s, m.GuildID)
	if err != nil {
		return err
	}
	target, err := getMember(s, m.GuildID, targetID)
	if err != nil {
		if restStatus(err) == 404 {
			return &UserError{Msg: "Участник не найден на этом сервере."}
		}
		return err
	}
	botID := b.BotID()
	botMember, err := getMember(s, m.GuildID, botID)
	if err != nil {
		return err
	}
	var authorRoles []string
	if m.Member != nil {
		authorRoles = m.Member.Roles
	}
	if denied := checkCanBan(guild, botID, botMember.Roles, m.Author.ID, authorRoles, targetID, target.Roles); denied != "" {
		return &UserError{Msg: denied}
	}

	displayName := memberDisplayName(target)
	auditReason := trimRunes(fmt.Sprintf("%s: %s", m.Author.Username, reason), 480)

	dmSent := tryDM(s, targetID, "вас забанили **НАХУЙ** модераторы сервера.")
	if err := s.GuildBanCreateWithReason(m.GuildID, targetID, auditReason, 0); err != nil {
		if dmSent { // перестраховка: человек не должен остаться с ложным уведомлением
			tryDM(s, targetID, "уведомление выше ошибочно: блокировка не выполнена.")
		}
		if restStatus(err) == 403 {
			return &UserError{Msg: "недостаточно прав для блокировки этого участника."}
		}
		return err
	}

	// Бан уже выполнен: сбой отправки подтверждения не должен выглядеть как провал бана.
	return b.Reply(m, fmt.Sprintf("пользователь %s забанен.", displayName))
}

func (bm *banModule) cmdUnban(c *CmdContext) error {
	b, s, m := c.Bot, c.S, c.M

	idArg, reason := splitFirstWord(c.Args)
	if idArg == "" {
		return usageError(c)
	}
	userID, ok := parseUserID(idArg)
	if !ok {
		return &UserError{Msg: "Не смог разобрать ID: нужен числовой ID пользователя."}
	}
	if reason == "" {
		reason = defaultBanReason
	}

	user, err := s.User(userID)
	if err != nil {
		if restStatus(err) == 404 {
			return &UserError{Msg: "пользователь с таким ID не найден."}
		}
		return err
	}
	// Сначала разбан: если пользователя нет в бан-листе, получим 404 и не пошлём ложное ЛС.
	if err := s.GuildBanDelete(m.GuildID, userID); err != nil {
		switch restStatus(err) {
		case 404:
			return &UserError{Msg: "пользователь не находится в бан-листе."}
		case 403:
			return &UserError{Msg: "недостаточно прав для разбана этого участника."}
		}
		return err
	}
	bm.log.Info("Пользователь разбанен", "user", userID, "by", m.Author.Username, "reason", reason)
	tryDM(s, userID, "ты разбанен.")
	return b.Reply(m, fmt.Sprintf("пользователь %s разбанен.", user.Username))
}
