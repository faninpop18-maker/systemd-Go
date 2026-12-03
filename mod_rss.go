package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mmcdole/gofeed"
)

const (
	seenLimit          = 5000 // сколько ссылок храним в sent-файле
	entriesPerFeed     = 5
	seedEntriesPerFeed = 3 // при первом знакомстве с фидом не флудим: постим не больше стольких
	rssRequestTimeout  = 20 * time.Second
	rssRateLimitPause  = 3 * time.Hour
	rssFetchConcurrent = 3
	rssMaxBody         = 8 << 20
)

var rssHeaders = map[string]string{
	"User-Agent": "Mozilla/5.0 (X11; Linux x86_64; rv:128.0) Gecko/20100101 Firefox/128.0 SystemDBot/1.0",
	"Accept":     "application/rss+xml, application/xml, text/xml; q=0.9, */*; q=0.8",
}

// seenSet — множество увиденных ссылок ограниченного размера: при переполнении вытесняются самые старые.
// Без ограничения оно росло бы в памяти до перезапуска. Не потокобезопасно: защищается rssModule.mu.
type seenSet struct {
	limit int
	set   map[string]struct{}
	order []string // порядок добавления; живые записи начинаются с индекса head
	head  int
}

func newSeenSet(limit int) *seenSet {
	return &seenSet{limit: limit, set: map[string]struct{}{}}
}

func (s *seenSet) Has(link string) bool {
	_, ok := s.set[link]
	return ok
}

// Add добавляет ссылку; true, если она была новой.
func (s *seenSet) Add(link string) bool {
	if _, ok := s.set[link]; ok {
		return false
	}
	s.set[link] = struct{}{}
	s.order = append(s.order, link)
	for len(s.set) > s.limit {
		old := s.order[s.head]
		s.order[s.head] = ""
		s.head++
		delete(s.set, old)
	}
	// Периодически выбрасываем вытесненный «хвост» слайса, чтобы он сам не рос бесконечно.
	if s.head > 1024 && s.head*2 > len(s.order) {
		s.order = append([]string(nil), s.order[s.head:]...)
		s.head = 0
	}
	return true
}

func (s *seenSet) Len() int { return len(s.set) }

// Snapshot возвращает живые ссылки от старых к новым.
func (s *seenSet) Snapshot() []string { return append([]string(nil), s.order[s.head:]...) }

type feedItem struct {
	Title string
	Link  string
}

type fetchState int

const (
	fetchOK fetchState = iota
	fetchNotModified
	fetchRateLimited
	fetchFailed
)

type fetchResult struct {
	State fetchState
	Items []feedItem
}

type rssModule struct {
	cfg *Config
	log *slog.Logger
	bot *Bot
	hc  *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	sem    chan struct{}

	// Подменяются в тестах.
	fetch func(ctx context.Context, url string) fetchResult
	post  func(title, link string) bool
	save  func(links []string)

	mu            sync.Mutex // seen, etags, modifieds, disabledUntil
	seen          *seenSet
	etags         map[string]string
	modifieds     map[string]string
	disabledUntil map[string]time.Time

	fileMu    sync.Mutex // порядок блокировок: fileMu, затем mu (не наоборот)
	fileLines int        // сколько строк сейчас в sent-файле (под fileMu)
}

func newRSSModule(cfg *Config) Module {
	r := &rssModule{
		cfg:           cfg,
		log:           slog.Default().With("module", "rss"),
		hc:            &http.Client{Timeout: rssRequestTimeout},
		sem:           make(chan struct{}, rssFetchConcurrent),
		seen:          newSeenSet(seenLimit),
		etags:         map[string]string{},
		modifieds:     map[string]string{},
		disabledUntil: map[string]time.Time{},
	}
	r.fetch = r.fetchFeed
	r.post = r.postNews
	r.save = r.saveSeen
	return r
}

func (r *rssModule) Name() string { return "rss" }

func (r *rssModule) Start(b *Bot) error {
	r.bot = b
	if err := r.loadSeen(); err != nil {
		r.log.Warn("[RSS] Не удалось прочитать файл увиденных ссылок", "file", r.cfg.SentFile, "err", err)
	}
	if r.seen.Len() == 0 {
		r.log.Info("[RSS] Пустая база ссылок: для каждого фида запостим не больше новостей, чем задано лимитом", "limit", seedEntriesPerFeed)
	}
	if len(r.cfg.RSSChannelIDs) == 0 {
		r.log.Warn("[RSS] RSS_CHANNEL_IDS не задан: новости некуда постить, проверка лент отключена")
		return nil
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	go r.loop(r.ctx)
	return nil
}

func (r *rssModule) Stop() {
	if r.cancel != nil {
		r.cancel()
	}
}

// ---------- хранилище ----------

func (r *rssModule) loadSeen() error {
	f, err := os.Open(r.cfg.SentFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		if ln := strings.TrimSpace(sc.Text()); ln != "" {
			lines = append(lines, ln)
		}
	}
	scanErr := sc.Err()
	f.Close()
	if scanErr != nil {
		return scanErr
	}

	if len(lines) > seenLimit { // файл не должен расти вечно
		lines = lines[len(lines)-seenLimit:]
		if err := os.WriteFile(r.cfg.SentFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			r.log.Warn("[RSS] Не удалось обрезать файл увиденных ссылок", "err", err)
		}
	}
	r.mu.Lock()
	for _, ln := range lines {
		r.seen.Add(ln)
	}
	r.mu.Unlock()
	r.fileMu.Lock()
	r.fileLines = len(lines)
	r.fileMu.Unlock()
	return nil
}

func (r *rssModule) saveSeen(links []string) {
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	f, err := os.OpenFile(r.cfg.SentFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		r.log.Error("[RSS] Не удалось открыть файл увиденных ссылок", "err", err)
		return
	}
	_, werr := f.WriteString(strings.Join(links, "\n") + "\n")
	f.Close()
	if werr != nil {
		r.log.Error("[RSS] Не удалось записать файл увиденных ссылок", "err", werr)
		return
	}
	r.fileLines += len(links)
	if r.fileLines > seenLimit*2 { // файл не должен расти вечно и во время работы
		r.compactFileLocked()
	}
}

// compactFileLocked пересобирает sent-файл из актуального множества (вызывать под fileMu).
func (r *rssModule) compactFileLocked() {
	r.mu.Lock()
	links := r.seen.Snapshot()
	r.mu.Unlock()

	tmp := r.cfg.SentFile + ".tmp"
	data := []byte(strings.Join(links, "\n") + "\n")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		r.log.Warn("[RSS] Не удалось пересобрать файл увиденных ссылок", "err", err)
		return
	}
	if err := os.Rename(tmp, r.cfg.SentFile); err != nil {
		r.log.Warn("[RSS] Не удалось заменить файл увиденных ссылок", "err", err)
		_ = os.Remove(tmp)
		return
	}
	r.fileLines = len(links)
	r.log.Info("[RSS] Файл увиденных ссылок пересобран", "lines", len(links))
}

// ---------- сеть ----------

func (r *rssModule) fetchFeed(ctx context.Context, url string) fetchResult {
	fail := fetchResult{State: fetchFailed}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		r.log.Error("[RSS] Некорректный адрес ленты", "url", url, "err", err)
		return fail
	}
	for k, v := range rssHeaders {
		req.Header.Set(k, v)
	}
	r.mu.Lock()
	if et := r.etags[url]; et != "" {
		req.Header.Set("If-None-Match", et)
	}
	if lm := r.modifieds[url]; lm != "" {
		req.Header.Set("If-Modified-Since", lm)
	}
	r.mu.Unlock()

	resp, err := r.hc.Do(req)
	if err != nil {
		r.log.Error("[RSS] Ошибка соединения", "url", url, "err", err)
		return fail
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return fetchResult{State: fetchRateLimited}
	case http.StatusNotModified:
		return fetchResult{State: fetchNotModified}
	case http.StatusOK:
		// продолжаем
	default:
		r.log.Warn("[RSS] Ошибка ленты", "url", url, "status", resp.StatusCode)
		return fail
	}

	r.mu.Lock()
	if et := resp.Header.Get("ETag"); et != "" {
		r.etags[url] = et
	}
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		r.modifieds[url] = lm
	}
	r.mu.Unlock()

	body, err := io.ReadAll(io.LimitReader(resp.Body, rssMaxBody))
	if err != nil {
		r.log.Error("[RSS] Ошибка чтения ответа", "url", url, "err", err)
		return fail
	}
	if strings.TrimSpace(string(body)) == "" {
		return fail
	}
	feed, err := gofeed.NewParser().ParseString(string(body))
	if err != nil {
		r.log.Warn("[RSS] Не удалось разобрать ленту", "url", url, "err", err)
		return fail
	}
	items := make([]feedItem, 0, len(feed.Items))
	for _, it := range feed.Items {
		if it == nil {
			continue
		}
		title := strings.TrimSpace(it.Title)
		if title == "" {
			title = "Без названия"
		}
		items = append(items, feedItem{Title: title, Link: strings.TrimSpace(it.Link)})
	}
	return fetchResult{State: fetchOK, Items: items}
}

// ---------- постинг ----------

// postNews: true, если новость доставлена хотя бы в один канал. Иначе её нельзя считать увиденной.
func (r *rssModule) postNews(title, link string) bool {
	msg := "**" + trimRunes(title, 1500) + "**\n" + link
	delivered := false
	for _, ch := range r.cfg.RSSChannelIDs {
		if err := r.bot.Send(ch, msg); err != nil {
			r.log.Error("[RSS] Ошибка отправки в канал", "channel", ch, "err", err)
			continue
		}
		delivered = true
	}
	return delivered
}

// ---------- основной цикл ----------

func (r *rssModule) clearCache(url string) {
	r.mu.Lock()
	delete(r.etags, url)
	delete(r.modifieds, url)
	r.mu.Unlock()
}

func (r *rssModule) markSeen(links ...string) {
	r.mu.Lock()
	for _, l := range links {
		r.seen.Add(l)
	}
	r.mu.Unlock()
}

func (r *rssModule) processURL(ctx context.Context, url string) {
	r.mu.Lock()
	if until, ok := r.disabledUntil[url]; ok {
		if time.Now().Before(until) {
			r.mu.Unlock()
			return
		}
		delete(r.disabledUntil, url)
	}
	r.mu.Unlock()

	select {
	case r.sem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	res := r.fetch(ctx, url)
	<-r.sem

	switch res.State {
	case fetchRateLimited:
		r.mu.Lock()
		r.disabledUntil[url] = time.Now().Add(rssRateLimitPause)
		r.mu.Unlock()
		r.log.Warn("[RSS] Лимит запросов (429): отключаем парсинг на 3 часа", "url", url)
		return
	case fetchNotModified, fetchFailed:
		return
	}
	if len(res.Items) == 0 {
		return
	}

	limit := len(res.Items)
	if limit > entriesPerFeed {
		limit = entriesPerFeed
	}
	var candidates []feedItem
	withLink := 0
	r.mu.Lock()
	for _, it := range res.Items[:limit] {
		if it.Link == "" {
			continue
		}
		withLink++
		if !r.seen.Has(it.Link) {
			candidates = append(candidates, it)
		}
	}
	r.mu.Unlock()
	if len(candidates) == 0 {
		return
	}

	// Если ВСЕ просмотренные записи фида оказались новыми — это либо фид видим впервые (только что
	// добавили в список), либо бот долго не проверял его. В обоих случаях не флудим.
	toPost := candidates
	if len(candidates) == withLink && len(candidates) > seedEntriesPerFeed {
		toPost = candidates[:seedEntriesPerFeed]
		skipped := candidates[seedEntriesPerFeed:]
		links := make([]string, 0, len(skipped))
		for _, it := range skipped {
			links = append(links, it.Link)
		}
		r.markSeen(links...) // намеренно пропущенные помечаем увиденными сразу
		r.save(links)
	}

	// Остальные помечаем увиденными ТОЛЬКО после успешной отправки: при сбое новость попробуем снова
	// в следующем цикле, а не потеряем навсегда.
	var delivered []string
	for i := len(toPost) - 1; i >= 0; i-- { // старые первыми: в канале хронологический порядок
		it := toPost[i]
		if r.post(it.Title, it.Link) {
			r.markSeen(it.Link)
			delivered = append(delivered, it.Link)
		}
	}
	if len(delivered) > 0 {
		r.save(delivered)
	}

	// Не всё доставлено: сбрасываем ETag/Last-Modified, иначе сервер ответит 304 «не менялось»,
	// и повторная отправка не произойдёт, пока фид сам не обновится.
	if len(delivered) < len(toPost) {
		r.clearCache(url)
	}
}

func (r *rssModule) loop(ctx context.Context) {
	select {
	case <-r.bot.Ready():
	case <-ctx.Done():
		return
	}
	r.log.Info("[RSS] Цикл проверки новостей запущен.")
	for {
		var wg sync.WaitGroup
		for _, u := range r.cfg.RSSURLs {
			wg.Add(1)
			go func(url string) {
				defer wg.Done()
				defer func() {
					if rec := recover(); rec != nil {
						r.log.Error("[RSS] Паника при обработке ленты", "url", url, "panic", rec)
					}
				}()
				r.processURL(ctx, url)
			}(u)
		}
		wg.Wait()

		select {
		case <-ctx.Done():
			return
		case <-time.After(r.cfg.RSSInterval):
		}
	}
}
