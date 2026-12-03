package main

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
)

// trimRunes обрезает строку до limit символов (не байт) и добавляет «…».
func trimRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return string(r[:limit]) + "…"
}

// chunkRunes режет строку на куски не длиннее size символов.
func chunkRunes(s string, size int) []string {
	if s == "" {
		return nil
	}
	r := []rune(s)
	var out []string
	for len(r) > size {
		out = append(out, string(r[:size]))
		r = r[size:]
	}
	return append(out, string(r))
}

var mentionReplacer = strings.NewReplacer(
	"@everyone", "@\u200beveryone",
	"@here", "@\u200bhere",
	"<@&", "<@\u200b&",
)

// sanitizeMentions не даёт тексту (в том числе ответу модели) пинговать @everyone/@here и роли.
func sanitizeMentions(s string) string { return mentionReplacer.Replace(s) }

// splitFirstWord делит строку на первое слово и остаток.
func splitFirstWord(s string) (first, rest string) {
	s = strings.TrimSpace(s)
	i := strings.IndexFunc(s, unicode.IsSpace)
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSpace(s[i:])
}

var userIDRe = regexp.MustCompile(`^(?:<@!?(\d{5,25})>|(\d{5,25}))$`)

// parseUserID принимает упоминание <@id>/<@!id> или голый числовой ID.
func parseUserID(arg string) (string, bool) {
	m := userIDRe.FindStringSubmatch(strings.TrimSpace(arg))
	if m == nil {
		return "", false
	}
	if m[1] != "" {
		return m[1], true
	}
	return m[2], true
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// restStatus возвращает HTTP-статус ошибки REST API Discord (0, если это не она).
func restStatus(err error) int {
	var re *discordgo.RESTError
	if errors.As(err, &re) && re.Response != nil {
		return re.Response.StatusCode
	}
	return 0
}

// restCode возвращает внутренний код ошибки Discord (например 50035), 0 если его нет.
func restCode(err error) int {
	var re *discordgo.RESTError
	if errors.As(err, &re) && re.Message != nil {
		return re.Message.Code
	}
	return 0
}

func memberDisplayName(m *discordgo.Member) string {
	if m == nil {
		return "?"
	}
	if m.Nick != "" {
		return m.Nick
	}
	if m.User != nil {
		return m.User.Username
	}
	return "?"
}
