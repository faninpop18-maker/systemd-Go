package main

import (
	"github.com/bwmarrin/discordgo"
)

const permAll = ^int64(0)

func getGuild(s *discordgo.Session, id string) (*discordgo.Guild, error) {
	if g, err := s.State.Guild(id); err == nil && g != nil {
		return g, nil
	}
	return s.Guild(id)
}

func getMember(s *discordgo.Session, guildID, userID string) (*discordgo.Member, error) {
	if m, err := s.State.Member(guildID, userID); err == nil && m != nil {
		return m, nil
	}
	return s.GuildMember(guildID, userID)
}

// guildPerms считает права участника на уровне сервера: владелец и администратор имеют все права.
func guildPerms(g *discordgo.Guild, userID string, roleIDs []string) int64 {
	if g == nil {
		return 0
	}
	if userID == g.OwnerID {
		return permAll
	}
	have := make(map[string]bool, len(roleIDs))
	for _, id := range roleIDs {
		have[id] = true
	}
	var perms int64
	for _, r := range g.Roles {
		if r == nil {
			continue
		}
		if r.ID == g.ID || have[r.ID] { // роль @everyone имеет ID сервера
			perms |= r.Permissions
		}
	}
	if perms&discordgo.PermissionAdministrator != 0 {
		return permAll
	}
	return perms
}

// topRolePosition — позиция высшей роли участника (0, если ролей нет).
func topRolePosition(g *discordgo.Guild, roleIDs []string) int {
	have := make(map[string]bool, len(roleIDs))
	for _, id := range roleIDs {
		have[id] = true
	}
	top := 0
	for _, r := range g.Roles {
		if r != nil && have[r.ID] && r.Position > top {
			top = r.Position
		}
	}
	return top
}

// checkCanBan возвращает текст отказа или "" если бан допустим. Проверяет именно ПРАВО бота банить,
// а не только иерархию ролей, чтобы не слать «вас забанили» перед заведомо провальным баном.
func checkCanBan(g *discordgo.Guild, botID string, botRoles []string, authorID string, authorRoles []string, targetID string, targetRoles []string) string {
	if guildPerms(g, botID, botRoles)&discordgo.PermissionBanMembers == 0 {
		return "у бота нет права банить участников."
	}
	if targetID == authorID {
		return "себя банить нельзя."
	}
	if targetID == g.OwnerID {
		return "владельца сервера забанить нельзя."
	}
	targetPos := topRolePosition(g, targetRoles)
	if targetPos >= topRolePosition(g, botRoles) {
		return "роль этого участника не ниже роли бота, не могу его забанить."
	}
	if authorID != g.OwnerID && targetPos >= topRolePosition(g, authorRoles) {
		return "роль этого участника не ниже твоей."
	}
	return ""
}
