package main

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	spamWindow  = 60 * time.Second // окно, в котором считаются повторы
	maxRepeated = 3                // столько одинаковых сообщений (суммарно по ВСЕМ каналам) = спам
	spamTimeout = 30 * time.Minute // длительность мута

	spamSweepEvery     = 5 * time.Minute
	perUserWindowLimit = 50

	redhatInsultReply   = "пиздабол ебучий сосунок ебанный ебальник завали у нас за такое в RedHat пиздят"
	spamWarningTemplate = " Бро редхат такой хуйней не гордиться"
)

type spamEntry struct {
	At        time.Time
	Key       string
	MsgID     string
	ChannelID string
}

// spamTracker помнит последние сообщения каждого пользователя (по всем каналам сразу).
type spamTracker struct {
	mu     sync.Mutex
	window time.Duration
	hist   map[string][]spamEntry
}

func newSpamTracker(window time.Duration) *spamTracker {
	return &spamTracker{window: window, hist: map[string][]spamEntry{}}
}

// Add регистрирует сообщение. Если одинаковых сообщений набралось maxRepeated, возвращает их все
// (и забывает), иначе nil. Сравнение без учёта регистра и крайних пробелов.
func (t *spamTracker) Add(userID string, e spamEntry) []spamEntry {
	t.mu.Lock()
	defer t.mu.Unlock()

	kept := t.hist[userID][:0:0]
	for _, old := range t.hist[userID] {
		if e.At.Sub(old.At) <= t.window {
			kept = append(kept, old)
		}
	}
	kept = append(kept, e)
	if len(kept) > perUserWindowLimit {
		kept = kept[len(kept)-perUserWindowLimit:]
	}

	var dups, rest []spamEntry
	for _, x := range kept {
		if x.Key == e.Key {
			dups = append(dups, x)
		} else {
			rest = append(rest, x)
		}
	}
	if len(dups) >= maxRepeated {
		t.hist[userID] = rest
		return dups
	}
	t.hist[userID] = kept
	return nil
}

// Sweep выкидывает неактивных пользователей, чтобы память не росла бесконечно.
func (t *spamTracker) Sweep(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for uid, h := range t.hist {
		if len(h) == 0 || now.Sub(h[len(h)-1].At) > t.window {
			delete(t.hist, uid)
		}
	}
}

type moderationModule struct {
	cfg    *Config
	log    *slog.Logger
	spam   *spamTracker
	cancel context.CancelFunc
}

func newModerationModule(cfg *Config) Module {
	return &moderationModule{
		cfg:  cfg,
		log:  slog.Default().With("module", "moderation"),
		spam: newSpamTracker(spamWindow),
	}
}

func (mm *moderationModule) Name() string { return "moderation" }

func (mm *moderationModule) Start(b *Bot) error {
	ctx, cancel := context.WithCancel(context.Background())
	mm.cancel = cancel
	go func() {
		t := time.NewTicker(spamSweepEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				mm.spam.Sweep(time.Now())
			}
		}
	}()
	return nil
}

func (mm *moderationModule) Stop() {
	if mm.cancel != nil {
		mm.cancel()
	}
}

func (mm *moderationModule) OnMemberJoin(b *Bot, m *discordgo.GuildMemberAdd) {
	if mm.cfg.WelcomeChannelID == "" || m.User == nil {
		return
	}
	text := strings.TrimSpace(m.User.Mention() + "\n" + mm.cfg.WelcomeGIF)
	if err := b.Send(mm.cfg.WelcomeChannelID, text); err != nil {
		mm.log.Error("[MODERATION] Ошибка приветствия", "channel", mm.cfg.WelcomeChannelID, "err", err)
		b.sup.HandleError("moderation", err)
	}
}

func (mm *moderationModule) OnMessage(b *Bot, m *discordgo.MessageCreate) {
	if m.GuildID == "" {
		return
	}
	content := strings.TrimSpace(m.Content)
	if content == "" {
		return
	}
	lower := strings.ToLower(content)

	// --- Анти-спам: 3 одинаковых сообщения (в одном канале или в разных) -> удалить и замутить ---
	spam := mm.spam.Add(m.Author.ID, spamEntry{At: time.Now(), Key: lower, MsgID: m.ID, ChannelID: m.ChannelID})
	if spam != nil {
		mm.punish(b, m, spam)
		return
	}

	// --- Кастомные триггеры ---
	switch {
	case strings.Contains(lower, "redhat говно"):
		_ = b.Send(m.ChannelID, redhatInsultReply)
	case strings.Contains(lower, "редхат") && mm.cfg.RedhatVideoURL != "":
		_ = b.Send(m.ChannelID, mm.cfg.RedhatVideoURL)
	}
}

// punish удаляет спам-сообщения (в каждом канале параллельно), мутит пользователя и пишет предупреждение.
func (mm *moderationModule) punish(b *Bot, m *discordgo.MessageCreate, spam []spamEntry) {
	s := b.session
	mm.log.Info("[MODERATION] Спам: 3 одинаковых сообщения", "user", m.Author.Username, "messages", len(spam))

	byChannel := map[string][]string{}
	for _, e := range spam {
		byChannel[e.ChannelID] = append(byChannel[e.ChannelID], e.MsgID)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		mm.timeout(s, m)
	}()
	for ch, ids := range byChannel {
		wg.Add(1)
		go func(ch string, ids []string) {
			defer wg.Done()
			mm.deleteMessages(s, ch, ids)
		}(ch, ids)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = b.Send(m.ChannelID, m.Author.Mention()+spamWarningTemplate)
	}()
	wg.Wait()
}

func (mm *moderationModule) timeout(s *discordgo.Session, m *discordgo.MessageCreate) {
	until := time.Now().Add(spamTimeout)
	err := s.GuildMemberTimeout(m.GuildID, m.Author.ID, &until)
	if err == nil {
		return
	}
	if restStatus(err) == 403 {
		mm.log.Warn("[MODERATION] Не удалось выдать таймаут: боту нужно право «Тайм-аут участников» и роль выше роли нарушителя "+
			"(владельца сервера и администраторов замутить нельзя)", "user", m.Author.Username)
		return
	}
	mm.log.Error("[MODERATION] Ошибка выдачи таймаута", "user", m.Author.Username, "err", err)
}

// deleteMessages удаляет сообщения одного канала: массово, а если не вышло, по одному.
func (mm *moderationModule) deleteMessages(s *discordgo.Session, channelID string, ids []string) {
	if len(ids) > 1 {
		err := s.ChannelMessagesBulkDelete(channelID, ids)
		if err == nil {
			return
		}
		mm.log.Debug("[MODERATION] Массовое удаление не удалось, удаляю по одному", "channel", channelID, "err", err)
	}
	for _, id := range ids {
		if err := s.ChannelMessageDelete(channelID, id); err != nil {
			mm.log.Warn("[MODERATION] Не удалось удалить сообщение (нужно право «Управлять сообщениями»)", "channel", channelID, "err", err)
		}
	}
}
