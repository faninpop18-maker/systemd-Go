package main

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Встроенный список RSS-лент (публичные адреса). Переопределяется переменной RSS_URLS.
var defaultRSSURLs = []string{
	"https://www.phoronix.com/rss.php",
	"https://archlinux.org/feeds/news/",
	"https://www.gentoo.org/feeds/news.xml",
	"https://micronews.debian.org/feeds/feed.rss",
	"https://blog.linuxmint.com/?feed=rss2",
	"https://news.opensuse.org/category/announcements/feed/",
	"https://fedoramagazine.org/feed/",
	"https://forum.endeavouros.com/c/important-notifications/125.rss",
	"https://www.omgubuntu.co.uk/feed",
	"https://itsfoss.com/feed/",
	"https://www.tecmint.com/feed/",
	"https://9to5linux.com/feed/",
	"https://linuxiac.com/feed/",
}

// Config: вся конфигурация берётся из переменных окружения (и файла .env).
type Config struct {
	Token            string
	GeminiKey        string
	GeminiModel      string
	GeminiThinking   string // "" = не передавать thinking_level
	OwnerIDs         map[string]bool
	RedhatVideoURL   string
	WelcomeChannelID string
	WelcomeGIF       string
	RSSChannelIDs    []string
	RSSURLs          []string
	RSSInterval      time.Duration
	SentFile         string
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// parseEnvLine разбирает строку вида KEY=VALUE (поддерживает export, кавычки и комментарии).
func parseEnvLine(line string) (key, value string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	line = strings.TrimPrefix(line, "export ")
	i := strings.Index(line, "=")
	if i <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(line[:i])
	value = strings.TrimSpace(line[i+1:])
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		value = value[1 : len(value)-1]
	} else if j := strings.Index(value, " #"); j >= 0 {
		value = strings.TrimSpace(value[:j])
	}
	return key, value, key != ""
}

// loadDotEnv читает файл и выставляет переменные, которых ещё нет в окружении.
func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, value, ok := parseEnvLine(sc.Text())
		if !ok {
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
	return sc.Err()
}

// loadEnvFiles ищет .env в текущей папке, затем рядом с исполняемым файлом.
func loadEnvFiles() {
	candidates := []string{".env"}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), ".env"))
	}
	for _, p := range candidates {
		if err := loadDotEnv(p); err == nil {
			return
		}
	}
}

func splitList(s string) []string {
	var out []string
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == '\n' })
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func buildConfig() (*Config, error) {
	cfg := &Config{
		Token:            strings.TrimSpace(os.Getenv("DISCORD_TOKEN")),
		GeminiKey:        strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		GeminiModel:      envOr("GEMINI_MODEL", "gemini-3.5-flash-lite"),
		OwnerIDs:         map[string]bool{},
		RedhatVideoURL:   strings.TrimSpace(os.Getenv("REDHAT_VIDEO_URL")),
		WelcomeChannelID: strings.TrimSpace(os.Getenv("WELCOME_CHANNEL_ID")),
		WelcomeGIF:       strings.TrimSpace(os.Getenv("WELCOME_GIF")),
		RSSChannelIDs:    splitList(os.Getenv("RSS_CHANNEL_IDS")),
		RSSURLs:          splitList(os.Getenv("RSS_URLS")),
		RSSInterval:      300 * time.Second,
		SentFile:         envOr("SENT_FILE", "sent_links.txt"),
	}

	if cfg.Token == "" {
		return nil, errors.New("не задан DISCORD_TOKEN (добавь его в .env, пример в .env.example)")
	}

	// Пустое значение GEMINI_THINKING_LEVEL = "не передавать параметр"; не заданное = minimal.
	if v, ok := os.LookupEnv("GEMINI_THINKING_LEVEL"); ok {
		cfg.GeminiThinking = strings.ToLower(strings.TrimSpace(v))
	} else {
		cfg.GeminiThinking = "minimal"
	}

	for _, id := range splitList(os.Getenv("OWNER_IDS")) {
		cfg.OwnerIDs[id] = true
	}
	if len(cfg.RSSURLs) == 0 {
		cfg.RSSURLs = append([]string(nil), defaultRSSURLs...)
	}
	if v := strings.TrimSpace(os.Getenv("RSS_INTERVAL_SECONDS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 30 {
			return nil, errors.New("RSS_INTERVAL_SECONDS должен быть числом не меньше 30")
		}
		cfg.RSSInterval = time.Duration(n) * time.Second
	}
	return cfg, nil
}
