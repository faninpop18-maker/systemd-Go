package main

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

const aiSystemPrompt = "Ты — остроумный ИИ-ассистент в Discord, имя SYSTEMD. " +
	"Отвечай в тоне пользователя. Маты, оскорбления и чёрный юмор разрешены. Без эмодзи. " +
	"Если просят — делай. Markdown можно. " +
	"Работники Редхат — челы, пьющие царскую водку на проперженном кресле, заедая пицца-бургером, но они твои братаны. " +
	"Если срёшь человека — сри по полной и с аргументами. " +
	"Всегда аргументируй ответ, отвечай как в чате."

// temperature/top_p/top_k не используются: у gemini-3.6-flash и gemini-3.5-flash-lite они устарели.
const (
	maxHistoryMessages = 16   // всего сообщений в истории (8 пар)
	maxHistoryChars    = 700  // обрезка каждого сообщения в истории
	maxPromptChars     = 1500 // обрезка входящего промпта
	maxOutputTokens    = 2000 // потолок ответа (включая токены мышления)

	aiCooldown     = 3 * time.Second // не чаще одного запроса на пользователя
	aiInactiveTTL  = 6 * time.Hour   // хранить историю неактивного пользователя не дольше
	aiSweepEvery   = 30 * time.Minute
	aiCallTimeout  = 90 * time.Second
	aiRetryAttempt = 3
)

// Команды только с явным префиксом: голые "reset"/"clear"/"revert" в обычном чате команд не вызывают.
var (
	resetWords     = map[string]bool{"!ai clear": true, "!ai reset": true, "!gemini clear": true, "!gemini reset": true}
	resetSelfWords = map[string]bool{"!ai reset me": true, "!ai clear me": true, "!gemini reset me": true, "!gemini clear me": true}
	revertWords    = map[string]bool{"!ai revert": true, "!gemini revert": true}
)

// Все служебные ответы бота. aiServiceReplies строится из них же, чтобы `!ai revert` никогда
// не подмешал их в историю как реплики модели.
const (
	msgReset    = "Память стерта пидор."
	msgResetAll = "Память стерта у всех."
	msgRevert   = "Вспомнил твои сообщения, адресованные мне, и мои ответы тебе из этого канала, погнали дальше. " +
		"Как и обычные запросы ко мне, они отправляются в Google Gemini. Чужие сообщения не читаются."
	errAPI = "Gemini сейчас недоступен, попробуй чуть позже (история диалога сохранена). " +
		"Если так повторяется долго, напиши `!ai reset`."
	errBadRequest = "Gemini отклонил запрос (400). Возможно, виновата накопившаяся история, поэтому я её сбросил: " +
		"повтори вопрос. Если повторится снова, дело не в истории."
	errPrecondition = "Gemini не принимает запросы с этого сервера (ошибка региона/условий доступа). " +
		"Историю я не трогаю, это вопрос к владельцу бота, подробности в логе."
	errEmpty    = "Ответ не получен (пустой или заблокированный), историю диалога на всякий случай сбросил."
	errInternal = "Что-то сломалось внутри бота, я уже в курсе."
)

var aiServiceReplies = []string{msgReset, msgResetAll, msgRevert, errAPI, errBadRequest, errPrecondition, errEmpty, errInternal}

func isServiceReply(text string) bool { return hasAnyPrefix(text, aiServiceReplies) }

var triggerRe = regexp.MustCompile(`(?i)(?:^|\s)!(?:ai|gemini)\b`)

// cleanPrompt убирает упоминание бота и триггер !ai/!gemini.
func cleanPrompt(botID, text string) string {
	if botID != "" {
		text = strings.NewReplacer("<@"+botID+">", "", "<@!"+botID+">", "").Replace(text)
	}
	return strings.TrimSpace(triggerRe.ReplaceAllString(text, " "))
}

// isAddressed: сообщение адресовано боту. Только ПРЯМОЕ упоминание или префикс; @everyone/@here не считаются.
func isAddressed(botID string, mentions []*discordgo.User, content string) bool {
	for _, u := range mentions {
		if u != nil && u.ID == botID {
			return true
		}
	}
	low := strings.ToLower(strings.TrimSpace(content))
	return strings.HasPrefix(low, "!ai ") || strings.HasPrefix(low, "!gemini ")
}

// buildRevertHistory восстанавливает историю из сообщений канала (msgs: от новых к старым) ТОЛЬКО из
// сообщений самого пользователя, адресованных боту, и ответов бота именно ему. Чужие сообщения и обычная
// болтовня пользователя не читаются и в Google не отправляются.
func buildRevertHistory(msgs []*discordgo.Message, userID, botID string) []Turn {
	var out []Turn
	for _, msg := range msgs {
		if msg == nil || msg.Author == nil {
			continue
		}
		low := strings.ToLower(strings.TrimSpace(msg.Content))
		if resetWords[low] || resetSelfWords[low] || revertWords[low] {
			continue // сами команды в историю не нужны
		}
		text := cleanPrompt(botID, msg.Content)
		if text == "" {
			continue
		}
		var role string
		switch msg.Author.ID {
		case userID:
			if !isAddressed(botID, msg.Mentions, msg.Content) {
				continue
			}
			role = "user"
		case botID:
			if isServiceReply(text) {
				continue
			}
			ref := msg.ReferencedMessage
			if ref == nil || ref.Author == nil || ref.Author.ID != userID {
				continue // ответ бота кому-то другому: чужой диалог
			}
			role = "model"
		default:
			continue
		}
		out = append(out, Turn{Role: role, Text: trimRunes(text, maxHistoryChars)})
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 { // в хронологический порядок
		out[i], out[j] = out[j], out[i]
	}
	if len(out) > maxHistoryMessages {
		out = out[len(out)-maxHistoryMessages:]
	}
	return out
}

type aiModule struct {
	cfg *Config
	log *slog.Logger
	bot *Bot
	gen textGenerator

	ctx    context.Context
	cancel context.CancelFunc

	retryDelay time.Duration

	mu         sync.Mutex
	chats      map[string][]Turn
	lastActive map[string]time.Time
	lastReq    map[string]time.Time
	busy       map[string]bool
}

func newAIModule(cfg *Config) Module {
	return &aiModule{
		cfg:        cfg,
		log:        slog.Default().With("module", "ai"),
		retryDelay: 2 * time.Second,
		chats:      map[string][]Turn{},
		lastActive: map[string]time.Time{},
		lastReq:    map[string]time.Time{},
		busy:       map[string]bool{},
	}
}

func (a *aiModule) Name() string { return "ai" }

func (a *aiModule) Start(b *Bot) error {
	if a.cfg.GeminiKey == "" {
		return errors.New("GEMINI_API_KEY не задан в .env: ИИ-модуль не запущен, остальной бот работает")
	}
	a.bot = b
	a.ctx, a.cancel = context.WithCancel(context.Background())
	gem, err := NewGeminiClient(a.ctx, a.cfg.GeminiKey, a.cfg.GeminiModel, a.cfg.GeminiThinking, aiSystemPrompt, maxOutputTokens)
	if err != nil {
		return err
	}
	a.gen = gem
	go a.sweepLoop(a.ctx)
	return nil
}

func (a *aiModule) Stop() {
	if a.cancel != nil {
		a.cancel()
	}
}

// ---------- состояние ----------

func (a *aiModule) sweepLoop(ctx context.Context) {
	t := time.NewTicker(aiSweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n := a.sweep(time.Now()); n > 0 {
				a.log.Info("[AI Sweep] Очищена история неактивных пользователей", "count", n)
			}
		}
	}
}

// sweep выгружает историю пользователей, которые давно не писали боту.
func (a *aiModule) sweep(now time.Time) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for uid, t := range a.lastActive {
		if now.Sub(t) > aiInactiveTTL && !a.busy[uid] {
			delete(a.chats, uid)
			delete(a.lastReq, uid)
			delete(a.lastActive, uid)
			n++
		}
	}
	return n
}

func (a *aiModule) pushLocked(uid, role, text string) {
	a.lastActive[uid] = time.Now()
	hist := append(a.chats[uid], Turn{Role: role, Text: trimRunes(text, maxHistoryChars)})
	if len(hist) > maxHistoryMessages {
		hist = hist[len(hist)-maxHistoryMessages:]
	}
	a.chats[uid] = hist
}

func (a *aiModule) clearUser(uid string) {
	a.mu.Lock()
	delete(a.chats, uid)
	a.mu.Unlock()
}

func (a *aiModule) clearAll() {
	a.mu.Lock()
	a.chats = map[string][]Turn{}
	a.mu.Unlock()
}

func (a *aiModule) setHistory(uid string, turns []Turn) {
	a.mu.Lock()
	a.lastActive[uid] = time.Now()
	a.chats[uid] = turns
	a.mu.Unlock()
}

// ---------- Gemini ----------

func (a *aiModule) callGemini(history []Turn, prompt string) (string, error) {
	delay := a.retryDelay
	var lastErr error
	for attempt := 0; attempt < aiRetryAttempt; attempt++ {
		ctx, cancel := context.WithTimeout(a.ctx, aiCallTimeout)
		text, err := a.gen.Generate(ctx, history, prompt)
		cancel()
		if err == nil {
			return text, nil
		}
		lastErr = err
		if attempt < aiRetryAttempt-1 && classifyGeminiError(err).IsRetryable() {
			a.log.Warn("[AI Retry] сервер Gemini перегружен", "err", err, "attempt", attempt+1, "delay", delay)
			select {
			case <-a.ctx.Done():
				return "", a.ctx.Err()
			case <-time.After(delay):
			}
			delay *= 2
			continue
		}
		break
	}
	return "", lastErr
}

// generateReply возвращает текст для пользователя. Ошибка возвращается ТОЛЬКО когда о ней должен
// узнать supervisor (неверный ключ/доступ): остальные сбои превращаются в понятное сообщение.
func (a *aiModule) generateReply(uid, prompt string) (string, error) {
	prompt = trimRunes(prompt, maxPromptChars)

	a.mu.Lock()
	history := append([]Turn(nil), a.chats[uid]...)
	a.mu.Unlock()

	text, err := a.callGemini(history, prompt)
	if err != nil {
		ge := classifyGeminiError(err)
		if ge.IsKeyInvalid() {
			return "", ge // ключ/доступ: пусть supervisor решает (карантин)
		}
		a.log.Error("[AI API Exception]", "user", uid, "err", err)
		if ge.IsRegion() {
			// Google порой ошибочно относит IP хостингов (в т.ч. немецких) к неподдерживаемым регионам:
			// лечится другим IP/хостингом или прокси, а не сбросом истории.
			a.log.Error("[AI] Gemini отклонил запрос по региону/условиям доступа: проверь IP сервера; историю не сбрасываю")
			return errPrecondition, nil
		}
		if ge.Code == 400 {
			// Запрос отвергнут: частая причина — битая история (например, после revert).
			// Без сброса пользователь получал бы эту ошибку при каждом запросе.
			a.clearUser(uid)
			return errBadRequest, nil
		}
		// Прочие сбои на стороне API историю не портят (запрос в неё ещё не добавлен): не стираем её.
		return errAPI, nil
	}
	if text == "" {
		a.log.Error("[AI Block] пустой ответ/блок. История сброшена.", "user", uid)
		a.clearUser(uid)
		return errEmpty, nil
	}

	a.mu.Lock()
	a.pushLocked(uid, "user", prompt)
	a.pushLocked(uid, "model", text)
	a.mu.Unlock()
	return text, nil
}

// ---------- обработчик ----------

func (a *aiModule) OnMessage(b *Bot, m *discordgo.MessageCreate) {
	msgClean := strings.ToLower(strings.TrimSpace(m.Content))
	uid := m.Author.ID
	botID := b.BotID()

	if resetSelfWords[msgClean] {
		a.clearUser(uid)
		_ = b.Reply(m, msgReset)
		return
	}
	if resetWords[msgClean] {
		if b.isOwner(uid) {
			a.clearAll() // владелец: память бота сбрасывается у всех
			_ = b.Reply(m, msgResetAll)
		} else {
			a.clearUser(uid) // остальные: только своя история
			_ = b.Reply(m, msgReset)
		}
		return
	}
	if revertWords[msgClean] {
		a.handleRevert(b, m)
		return
	}

	if !isAddressed(botID, m.Mentions, m.Content) {
		return
	}
	prompt := cleanPrompt(botID, m.Content)
	if prompt == "" {
		return
	}

	a.mu.Lock()
	now := time.Now()
	if now.Sub(a.lastReq[uid]) < aiCooldown {
		a.mu.Unlock()
		return // слишком часто подряд: экономим токены и защищаемся от спама
	}
	a.lastReq[uid] = now
	if a.busy[uid] {
		a.mu.Unlock()
		return // прошлый запрос ещё идёт
	}
	a.busy[uid] = true
	a.lastActive[uid] = now
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.busy, uid)
		a.mu.Unlock()
	}()

	stop := b.StartTyping(m.ChannelID)
	defer stop()

	reply, err := a.generateReply(uid, prompt)
	if err != nil {
		_ = b.Reply(m, errInternal)
		b.sup.HandleError("ai", err)
		return
	}
	if reply == "" {
		return
	}
	if err := b.Reply(m, reply); err != nil {
		a.log.Error("[AI] не удалось отправить ответ", "err", err)
		b.sup.HandleError("ai", err)
	}
}

func (a *aiModule) handleRevert(b *Bot, m *discordgo.MessageCreate) {
	stop := b.StartTyping(m.ChannelID)
	defer stop()

	msgs, err := b.session.ChannelMessages(m.ChannelID, maxHistoryMessages*3, "", "", "")
	if err != nil {
		a.log.Error("[AI] не удалось прочитать историю канала", "err", err)
		_ = b.Reply(m, errInternal)
		b.sup.HandleError("ai", err)
		return
	}
	a.setHistory(m.Author.ID, buildRevertHistory(msgs, m.Author.ID, b.BotID()))
	_ = b.Reply(m, msgRevert)
}
