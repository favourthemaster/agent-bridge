package telegram

import (
	"context"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// AccessChecker validates dynamic allowed users and groups persisted in storage.
type AccessChecker interface {
	IsAllowedUser(username string, userID int64) (bool, error)
	IsAllowedGroup(chatID int64) (bool, error)
}

// AuthMiddleware creates a middleware that silently drops any update not originating
// from the configured numeric Telegram user ID.
func AuthMiddleware(allowedUserID int64) bot.Middleware {
	return DynamicAuthMiddleware(allowedUserID, nil)
}

// DynamicAuthMiddleware authorizes the primary owner (ownerID) as well as any dynamically
// allowed usernames/IDs in private chats or in explicitly allowed group chats.
func DynamicAuthMiddleware(ownerID int64, checker AccessChecker) bot.Middleware {
	return func(next bot.HandlerFunc) bot.HandlerFunc {
		return func(ctx context.Context, b *bot.Bot, update *models.Update) {
			sender, chat, msgText := extractUpdateActor(update)
			if sender == nil || sender.ID == 0 {
				return
			}

			isOwner := ownerID != 0 && sender.ID == ownerID
			if !isOwner {
				if checker == nil {
					return
				}
				allowed, err := checker.IsAllowedUser(sender.Username, sender.ID)
				if err != nil || !allowed {
					return
				}
			}

			if chat != nil && (chat.Type == models.ChatTypeGroup || chat.Type == models.ChatTypeSupergroup) {
				if !isOwner || !isGroupBootstrapCommand(msgText) {
					if checker == nil {
						return
					}
					groupOK, err := checker.IsAllowedGroup(chat.ID)
					if err != nil || !groupOK {
						return
					}
				}
			} else if chat != nil && chat.Type != "" && chat.Type != models.ChatTypePrivate {
				// Ignore channel posts or unsupported chat types.
				return
			}

			next(ctx, b, update)
		}
	}
}

func extractUpdateActor(update *models.Update) (*models.User, *models.Chat, string) {
	if update == nil {
		return nil, nil, ""
	}
	if update.Message != nil {
		chat := update.Message.Chat
		return update.Message.From, &chat, update.Message.Text
	}
	if update.CallbackQuery != nil {
		from := update.CallbackQuery.From
		var chat *models.Chat
		if update.CallbackQuery.Message.Message != nil {
			c := update.CallbackQuery.Message.Message.Chat
			chat = &c
		}
		return &from, chat, ""
	}
	return nil, nil, ""
}

// isGroupBootstrapCommand lets the owner authorize or inspect a group right from inside
// that group before its chat ID has been added to allowed_groups.
func isGroupBootstrapCommand(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return false
	}
	cmd := strings.ToLower(fields[0])
	if idx := strings.Index(cmd, "@"); idx != -1 {
		cmd = cmd[:idx]
	}
	switch cmd {
	case "/group", "/groups", "/allowgroup", "/removegroup", "/allowlist", "/help", "/status":
		return true
	default:
		return false
	}
}
