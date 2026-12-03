package main

// Весь код, зависящий от google.golang.org/genai, сосредоточен в этом файле.
// Если сборка упала на SDK (имя поля/константы поменялось), чинить нужно только здесь:
// textContent, blockNoneSafety и сборка ThinkingConfig в Generate.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/genai"
)

// Turn — одно сообщение истории диалога. Role: "user" или "model".
type Turn struct {
	Role string
	Text string
}

// textGenerator — то, что нужно ИИ-модулю от клиента Gemini (позволяет подменять его в тестах).
type textGenerator interface {
	Generate(ctx context.Context, history []Turn, prompt string) (string, error)
}

// GeminiError — классифицированная ошибка Gemini API.
type GeminiError struct {
	Code   int    // HTTP-подобный код (0, если определить не удалось)
	Status string // INVALID_ARGUMENT, FAILED_PRECONDITION и т.п.
	Text   string // полный текст исходной ошибки
	Err    error
}

func (e *GeminiError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("gemini: code=%d status=%s %s", e.Code, e.Status, e.Text)
}

func (e *GeminiError) Unwrap() error { return e.Err }

// IsKeyInvalid: неверный ключ/нет доступа. У Gemini неверный ключ приходит и как 400.
func (e *GeminiError) IsKeyInvalid() bool {
	if e.Code == 401 || e.Code == 403 {
		return true
	}
	return strings.Contains(e.Text, "API key not valid") || strings.Contains(e.Text, "API_KEY_INVALID")
}

// IsRegion: «User location is not supported for the API use» (400 FAILED_PRECONDITION).
// Лечится другим IP/хостингом, а не сбросом истории диалога.
func (e *GeminiError) IsRegion() bool {
	if e.Code != 400 {
		return false
	}
	return e.Status == "FAILED_PRECONDITION" || strings.Contains(strings.ToLower(e.Text), "location is not supported")
}

// IsRetryable: перегрузка/лимит на стороне API (те же маркеры, что у Python-версии).
func (e *GeminiError) IsRetryable() bool {
	if e.Code == 429 || e.Code == 503 {
		return true
	}
	return strings.Contains(e.Text, "503") || strings.Contains(e.Text, "429") || strings.Contains(e.Text, "UNAVAILABLE")
}

var httpCodeRe = regexp.MustCompile(`\bError (\d{3})\b`)

var statusNames = []struct {
	name string
	code int
}{
	{"INVALID_ARGUMENT", 400},
	{"FAILED_PRECONDITION", 400},
	{"OUT_OF_RANGE", 400},
	{"UNAUTHENTICATED", 401},
	{"PERMISSION_DENIED", 403},
	{"NOT_FOUND", 404},
	{"RESOURCE_EXHAUSTED", 429},
	{"UNAVAILABLE", 503},
	{"DEADLINE_EXCEEDED", 504},
	{"INTERNAL", 500},
}

// classifyGeminiError не зависит от типа ошибки SDK: код и статус разбираются из текста
// («Error 400, Message: ..., Status: INVALID_ARGUMENT»), так что смена внутренних типов SDK
// классификацию не ломает.
func classifyGeminiError(err error) *GeminiError {
	if err == nil {
		return nil
	}
	var ge *GeminiError
	if errors.As(err, &ge) {
		return ge
	}
	ge = &GeminiError{Text: err.Error(), Err: err}
	if m := httpCodeRe.FindStringSubmatch(ge.Text); m != nil {
		if n, convErr := strconv.Atoi(m[1]); convErr == nil {
			ge.Code = n
		}
	}
	for _, s := range statusNames {
		if strings.Contains(ge.Text, s.name) {
			ge.Status = s.name
			if ge.Code == 0 {
				ge.Code = s.code
			}
			break
		}
	}
	if ge.Code == 0 {
		var ne net.Error
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			ge.Code, ge.Status = 504, "DEADLINE_EXCEEDED"
		case errors.As(err, &ne):
			ge.Code, ge.Status = 503, "UNAVAILABLE"
		}
	}
	return ge
}

// GeminiClient — тонкая обёртка над SDK.
type GeminiClient struct {
	client   *genai.Client
	model    string
	thinking string
	system   string
	maxOut   int32
}

func NewGeminiClient(ctx context.Context, apiKey, model, thinking, system string, maxOut int32) (*GeminiClient, error) {
	c, err := genai.NewClient(ctx, &genai.ClientConfig{APIKey: apiKey, Backend: genai.BackendGeminiAPI})
	if err != nil {
		return nil, err
	}
	return &GeminiClient{client: c, model: model, thinking: thinking, system: system, maxOut: maxOut}, nil
}

func textContent(role, text string) *genai.Content {
	return &genai.Content{Role: role, Parts: []*genai.Part{{Text: text}}}
}

func blockNoneSafety() []*genai.SafetySetting {
	cats := []genai.HarmCategory{
		genai.HarmCategoryHarassment,
		genai.HarmCategoryHateSpeech,
		genai.HarmCategorySexuallyExplicit,
		genai.HarmCategoryDangerousContent,
	}
	out := make([]*genai.SafetySetting, 0, len(cats))
	for _, c := range cats {
		out = append(out, &genai.SafetySetting{Category: c, Threshold: genai.HarmBlockThresholdBlockNone})
	}
	return out
}

// Generate отправляет историю + новый запрос. temperature/top_p/top_k намеренно НЕ передаются:
// у gemini-3.6-flash и gemini-3.5-flash-lite Google объявил их устаревшими.
func (g *GeminiClient) Generate(ctx context.Context, history []Turn, prompt string) (string, error) {
	contents := make([]*genai.Content, 0, len(history)+1)
	for _, t := range history {
		contents = append(contents, textContent(t.Role, t.Text))
	}
	contents = append(contents, textContent("user", prompt))

	cfg := &genai.GenerateContentConfig{
		SystemInstruction: textContent("", g.system),
		MaxOutputTokens:   g.maxOut,
		SafetySettings:    blockNoneSafety(),
	}
	if g.thinking != "" {
		cfg.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevel(g.thinking)}
	}

	resp, err := g.client.Models.GenerateContent(ctx, g.model, contents, cfg)
	if err != nil {
		return "", classifyGeminiError(err)
	}
	return strings.TrimSpace(resp.Text()), nil
}
