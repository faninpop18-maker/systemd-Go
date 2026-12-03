package main

import (
	"fmt"

	"github.com/bwmarrin/discordgo"
)

// Module — аналог кога discord.py. Start создаёт состояние и запускает фоновые горутины,
// Stop их останавливает. «Перезагрузка» модуля = Stop + создание нового экземпляра + Start.
type Module interface {
	Name() string
	Start(b *Bot) error
	Stop()
}

// Необязательные возможности модуля.
type MessageHandler interface {
	OnMessage(b *Bot, m *discordgo.MessageCreate)
}

type MemberJoinHandler interface {
	OnMemberJoin(b *Bot, m *discordgo.GuildMemberAdd)
}

type CommandProvider interface {
	Commands() []*Command
}

// Command — префиксная команда вида !ban. NeedPerms — нужные права автора на сервере.
type Command struct {
	Name      string
	Usage     string
	GuildOnly bool
	OwnerOnly bool
	NeedPerms int64
	Handler   func(c *CmdContext) error
}

type CmdContext struct {
	Bot  *Bot
	S    *discordgo.Session
	M    *discordgo.MessageCreate
	Args string
	Cmd  *Command
}

// UserError — ошибка, текст которой нужно показать пользователю (неверные аргументы, нехватка прав).
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

func usageError(c *CmdContext) error {
	return &UserError{Msg: fmt.Sprintf("Не хватает аргументов. Использование: `%s%s %s`", commandPrefix, c.Cmd.Name, c.Cmd.Usage)}
}

// panicError оборачивает перехваченную панику, чтобы supervisor мог её классифицировать.
type panicError struct {
	Value any
	Stack []byte
}

func (e *panicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }
