package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"
)

// ModuleController — то, что supervisor умеет делать с модулями (реализует Bot).
type ModuleController interface {
	StartModule(name string) error
	StopModule(name string)
	IsKnown(name string) bool
}

type errKind int

const (
	kindIgnore     errKind = iota // 403/404 Discord: нет прав на конкретное действие, не сбой модуля
	kindFatal                     // доступ запрещён/неверный ключ: перезагрузка не поможет -> карантин
	kindTransient                 // сеть/лимиты: модуль работает дальше, перезагрузка только сотрёт его состояние
	kindUnexpected                // паника/баг: перезагружаем модуль
)

// classifyError — те же правила, что у supervisor.py.
func classifyError(err error) errKind {
	var pe *panicError
	if errors.As(err, &pe) {
		return kindUnexpected
	}
	var ge *GeminiError
	if errors.As(err, &ge) {
		if ge.IsKeyInvalid() {
			return kindFatal
		}
		return kindTransient
	}
	if status := restStatus(err); status != 0 {
		switch status {
		case 403, 404:
			return kindIgnore
		case 401:
			return kindFatal
		}
		return kindTransient
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.As(err, &ne) {
		return kindTransient
	}
	return kindUnexpected
}

type svcState struct {
	failures       int
	openedAt       time.Time
	lastOK         time.Time
	quarantined    bool
	inProgress     bool
	retryScheduled bool
}

// Supervisor: классификация ошибок, перезагрузка модулей с backoff и карантин.
// В отличие от Python-версии карантин ВЫГРУЖАЕТ модуль, а не только запрещает его перезапуск.
type Supervisor struct {
	ctl ModuleController

	maxFailures int
	baseDelay   time.Duration
	maxDelay    time.Duration
	minInterval time.Duration // защита от перезагрузки на каждое сообщение при «горячей» ошибке

	mu     sync.Mutex
	states map[string]*svcState
}

func NewSupervisor(ctl ModuleController) *Supervisor {
	return &Supervisor{
		ctl:         ctl,
		maxFailures: 3,
		baseDelay:   2 * time.Second,
		maxDelay:    60 * time.Second,
		minInterval: 10 * time.Second,
		states:      map[string]*svcState{},
	}
}

func (s *Supervisor) state(name string) *svcState {
	st, ok := s.states[name]
	if !ok {
		st = &svcState{}
		s.states[name] = st
	}
	return st
}

func (s *Supervisor) IsQuarantined(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[name]
	return ok && st.quarantined
}

// Revive снимает карантин и сбрасывает счётчики ошибок.
func (s *Supervisor) Revive(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[name]
	if !ok {
		return false
	}
	*st = svcState{}
	slog.Info("Сервис вручную выведен из карантина.", "module", name)
	return true
}

func (s *Supervisor) quarantine(name string) {
	s.mu.Lock()
	s.state(name).quarantined = true
	s.mu.Unlock()
	s.ctl.StopModule(name)
	slog.Warn("Модуль ВЫГРУЖЕН (карантин). Вернуть: !revive "+name, "module", name)
}

// HandleError разбирает ошибку модуля. Перезагрузка запускается асинхронно: её может вызвать
// фоновая горутина самого модуля, а Stop() не должен блокироваться на ней.
func (s *Supervisor) HandleError(module string, err error) {
	if err == nil {
		return
	}
	if !s.ctl.IsKnown(module) {
		slog.Warn("[SUPERVISOR] Ошибка от неизвестного источника", "module", module, "err", err)
		return
	}
	switch classifyError(err) {
	case kindIgnore:
		slog.Debug("Игнорируемое исключение", "module", module, "err", err)
	case kindFatal:
		slog.Error("Фатальная ошибка доступа. В КАРАНТИН!", "module", module, "err", err)
		s.quarantine(module)
	case kindTransient:
		slog.Warn("Временный сбой, модуль продолжает работу", "module", module, "err", err)
	default:
		slog.Error("Непредвиденная ошибка в модуле", "module", module, "err", err)
		go s.Reload(module, "unexpected_exception", false)
	}
}

func (s *Supervisor) backoff(failures int) time.Duration {
	d := s.baseDelay
	for i := 1; i < failures; i++ {
		d *= 2
		if d >= s.maxDelay {
			return s.maxDelay
		}
	}
	return d
}

// Reload перезапускает модуль (Stop + новый экземпляр + Start) с backoff и карантином.
func (s *Supervisor) Reload(module, reason string, manual bool) bool {
	s.mu.Lock()
	st := s.state(module)
	if st.quarantined {
		s.mu.Unlock()
		slog.Error("Модуль в КАРАНТИНЕ. Перезапуск отменён.", "module", module)
		return false
	}
	if st.inProgress {
		s.mu.Unlock()
		slog.Warn("Перезапуск уже выполняется. Отмена.", "module", module)
		return false
	}
	now := time.Now()
	if !manual && !st.lastOK.IsZero() && now.Sub(st.lastOK) < s.minInterval {
		s.mu.Unlock()
		slog.Debug("Недавно уже перезапускался, пропускаю", "module", module, "reason", reason)
		return false
	}
	if st.failures > 0 {
		remaining := s.backoff(st.failures) - now.Sub(st.openedAt)
		if remaining > 0 {
			s.scheduleRetryLocked(module, st, remaining)
			s.mu.Unlock()
			slog.Info("Backoff ещё не истёк, запланирован отложенный запуск", "module", module, "remaining", remaining.Round(time.Millisecond))
			return false
		}
	}
	st.inProgress = true
	s.mu.Unlock()

	s.ctl.StopModule(module)
	err := s.ctl.StartModule(module)

	s.mu.Lock()
	st.inProgress = false
	if err == nil {
		st.failures = 0
		st.openedAt = time.Time{}
		st.lastOK = time.Now()
		s.mu.Unlock()
		slog.Info("Сервис успешно перезагружен", "module", module, "reason", reason)
		return true
	}
	st.failures++
	st.openedAt = time.Now()
	quarantined := st.failures >= s.maxFailures
	if quarantined {
		st.quarantined = true
	}
	failures := st.failures
	s.mu.Unlock()

	slog.Error("Ошибка при перезагрузке", "module", module, "err", err, "failures", failures, "max", s.maxFailures)
	if quarantined {
		slog.Error("Превышен лимит ошибок. В КАРАНТИН.", "module", module)
		s.ctl.StopModule(module)
	}
	return false
}

func (s *Supervisor) scheduleRetryLocked(module string, st *svcState, delay time.Duration) {
	if st.retryScheduled {
		return // второй таймер не нужен
	}
	st.retryScheduled = true
	time.AfterFunc(delay, func() {
		s.mu.Lock()
		st.retryScheduled = false
		s.mu.Unlock()
		slog.Info("Повторная попытка перезапуска после backoff", "module", module)
		s.Reload(module, "backoff_retry", false)
	})
}
