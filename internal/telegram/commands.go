package telegram

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agent-bridge/internal/config"
	"agent-bridge/internal/db"
	"agent-bridge/internal/formatter"
	"agent-bridge/internal/media"
	"agent-bridge/internal/runner"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

type CommandContext struct {
	ChatID    int64
	ChatType  models.ChatType
	ChatTitle string
	SenderID  int64
}

type CommandHandler struct {
	b               *bot.Bot
	cfg             *config.Config
	db              *db.DB
	runner          runner.Runner
	chatID          int64
	ownerID         int64
	botUsername     string
	session         *db.SessionRecord
	project         string
	onSessionChange func(session *db.SessionRecord, project string)
	sendFn          func(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error)
}

func NewCommandHandler(b *bot.Bot, cfg *config.Config, database *db.DB, r runner.Runner, chatID int64, session *db.SessionRecord, project string) *CommandHandler {
	var ownerID int64
	if cfg != nil {
		ownerID = cfg.Telegram.AllowedUserID
	}
	return &CommandHandler{
		b:       b,
		cfg:     cfg,
		db:      database,
		runner:  r,
		chatID:  chatID,
		ownerID: ownerID,
		session: session,
		project: project,
	}
}

func (c *CommandHandler) SetBotUsername(username string) {
	c.botUsername = strings.TrimPrefix(strings.TrimSpace(username), "@")
}

func (c *CommandHandler) SetOnSessionChange(fn func(session *db.SessionRecord, project string)) {
	c.onSessionChange = fn
}

func (c *CommandHandler) SetSession(session *db.SessionRecord, project string) {
	c.session = session
	c.project = project
	if c.onSessionChange != nil {
		c.onSessionChange(session, project)
	}
}

// HandleCommand executes a command targeting the default chatID as the owner.
func (c *CommandHandler) HandleCommand(ctx context.Context, cmdText string) bool {
	return c.HandleCommandWithContext(ctx, CommandContext{
		ChatID:   c.chatID,
		ChatType: models.ChatTypePrivate,
		SenderID: c.ownerID,
	}, cmdText)
}

// HandleCommandWithContext parses and executes slash commands (including /cmd@botname in groups).
func (c *CommandHandler) HandleCommandWithContext(ctx context.Context, cc CommandContext, cmdText string) bool {
	parts := strings.Fields(cmdText)
	if len(parts) == 0 {
		return false
	}

	rawCmd := strings.ToLower(parts[0])
	if !strings.HasPrefix(rawCmd, "/") {
		return false
	}

	if idx := strings.Index(rawCmd, "@"); idx != -1 {
		targetBot := rawCmd[idx+1:]
		if c.botUsername != "" && !strings.EqualFold(targetBot, c.botUsername) {
			return false
		}
		rawCmd = rawCmd[:idx]
	}

	if cc.ChatID == 0 {
		cc.ChatID = c.chatID
	}
	args := parts[1:]

	switch rawCmd {
	case "/help":
		c.cmdHelp(ctx, cc)
		return true
	case "/status":
		c.cmdStatus(ctx, cc)
		return true
	case "/stop":
		c.cmdStop(ctx, cc)
		return true
	case "/queue":
		c.cmdQueue(ctx, cc, args)
		return true
	case "/model":
		c.cmdModel(ctx, cc, args)
		return true
	case "/project":
		c.cmdProject(ctx, cc, args)
		return true
	case "/new":
		c.cmdNew(ctx, cc)
		return true
	case "/get":
		c.cmdGet(ctx, cc, args)
		return true
	case "/autoapprove":
		c.cmdAutoApprove(ctx, cc, args)
		return true
	case "/quiet":
		c.cmdSetVerbosity(ctx, cc, "quiet")
		return true
	case "/normal":
		c.cmdSetVerbosity(ctx, cc, "normal")
		return true
	case "/verbose":
		c.cmdSetVerbosity(ctx, cc, "verbose")
		return true
	case "/user", "/users":
		c.cmdUser(ctx, cc, args)
		return true
	case "/allowuser":
		c.cmdUser(ctx, cc, append([]string{"add"}, args...))
		return true
	case "/removeuser":
		c.cmdUser(ctx, cc, append([]string{"remove"}, args...))
		return true
	case "/group", "/groups":
		c.cmdGroup(ctx, cc, args)
		return true
	case "/allowgroup":
		c.cmdGroup(ctx, cc, append([]string{"add"}, args...))
		return true
	case "/removegroup":
		c.cmdGroup(ctx, cc, append([]string{"remove"}, args...))
		return true
	case "/allowlist":
		c.cmdAllowlist(ctx, cc)
		return true
	case "/sendto":
		c.cmdSendTo(ctx, cc, cmdText)
		return true
	}

	return false
}

func (c *CommandHandler) isOwner(senderID int64) bool {
	return c.ownerID == 0 || senderID == c.ownerID
}

func (c *CommandHandler) requireOwner(ctx context.Context, cc CommandContext) bool {
	if c.isOwner(cc.SenderID) {
		return true
	}
	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      "⛔ <b>Owner only:</b> Only the primary bot owner can manage allowed users/groups or send cross-chat messages.",
		ParseMode: models.ParseModeHTML,
	})
	return false
}

func (c *CommandHandler) sendMessage(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
	if c.sendFn != nil {
		return c.sendFn(ctx, params)
	}
	if c.b == nil {
		return nil, nil
	}
	return c.b.SendMessage(ctx, params)
}

func (c *CommandHandler) cmdHelp(ctx context.Context, cc CommandContext) {
	msg := `🤖 <b>agent-bridge Commands</b>

<b>Session &amp; Project:</b>
/project &lt;name&gt; - Switch to a configured project folder
/new - Start a fresh session in the current project
/status - Current project, model, verbosity, and runner state
/stop - Interrupt the current task (queue will continue)

<b>Models &amp; Progress:</b>
/model - Show model selector buttons
/model &lt;name&gt; - Switch directly to an allowed model
/quiet - Show only a 1-line progress indicator &amp; final answer
/normal - Standard in-place activity card &amp; expandable thinking
/verbose - Stream live tool stdout tails and full traces

<b>Files &amp; Queue:</b>
/get &lt;path&gt; - Send a file from the project folder
/queue - Show messages waiting in the queue
/queue clear - Clear all waiting messages
/autoapprove [on|off] - Toggle unattended tool execution

<b>Access Control &amp; Groups (Owner):</b>
/user add &lt;@username|id&gt; - Allow a username or user ID
/user remove &lt;@username|id&gt; - Remove an allowed user
/user list - List allowed users
/group add [chat_id] - Allow current group (or by chat ID)
/group remove [chat_id] - Remove current group (or by chat ID)
/group list - List allowed groups
/allowlist - Show all allowed users, groups, and current chat ID
/sendto &lt;chat_id|group_title&gt; &lt;msg&gt; - Send a message to an allowed chat
/help - Show this command list`

	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      msg,
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdStatus(ctx context.Context, cc CommandContext) {
	busyStr := "Idle"
	if c.runner != nil && c.runner.IsBusy() {
		busyStr = "Busy (executing task)"
	}

	autoApproveStr := "Disabled (prompts for approvals)"
	if c.runner != nil && c.runner.IsAutoApprove() {
		autoApproveStr = "Enabled (unattended execution)"
	}

	pCfg := c.cfg.Projects[c.project]
	msg := fmt.Sprintf(`📊 <b>Bridge Status</b>

<b>Project:</b> <code>%s</code>
<b>Path:</b> <code>%s</code>
<b>Model:</b> <code>%s</code>
<b>Verbosity:</b> <code>%s</code>
<b>Auto-Approve:</b> %s
<b>Runner State:</b> %s
<b>Session ID:</b> <code>%s</code>
<b>Chat ID:</b> <code>%d</code>`,
		formatter.EscapeHTML(c.project),
		formatter.EscapeHTML(pCfg.Path),
		formatter.EscapeHTML(c.session.Model),
		formatter.EscapeHTML(c.session.Verbosity),
		autoApproveStr,
		busyStr,
		formatter.EscapeHTML(c.session.ID),
		cc.ChatID,
	)

	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      msg,
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdStop(ctx context.Context, cc CommandContext) {
	if c.runner != nil {
		_ = c.runner.Interrupt()
	}
	_ = c.db.LogAudit("command_stop", fmt.Sprintf("session=%s chat=%d", c.session.ID, cc.ChatID))

	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      "🛑 <b>Task interrupted.</b> Proceeding to next queued message (if any)...",
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdQueue(ctx context.Context, cc CommandContext, args []string) {
	if len(args) > 0 && strings.ToLower(args[0]) == "clear" {
		cleared, err := c.db.ClearQueue(c.session.ID)
		if err != nil {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID: cc.ChatID,
				Text:   fmt.Sprintf("Failed to clear queue: %v", err),
			})
			return
		}
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("🗑 <b>Cleared %d queued message(s).</b>", cleared),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	count, err := c.db.GetPendingQueueCount(c.session.ID)
	if err != nil {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID: cc.ChatID,
			Text:   fmt.Sprintf("Failed to get queue count: %v", err),
		})
		return
	}

	msg := fmt.Sprintf("📬 <b>Message Queue:</b> %d message(s) waiting.\n<i>Use /queue clear to empty.</i>", count)
	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      msg,
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdModel(ctx context.Context, cc CommandContext, args []string) {
	if len(args) > 0 {
		newModel := args[0]
		valid := false
		for _, m := range c.cfg.Models {
			if m.ID == newModel {
				valid = true
				break
			}
		}
		if !valid {
			var allowed []string
			for _, m := range c.cfg.Models {
				allowed = append(allowed, m.ID)
			}
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      fmt.Sprintf("❌ Unknown model <code>%s</code>.\nAllowed models: <code>%s</code>", formatter.EscapeHTML(newModel), strings.Join(allowed, ", ")),
				ParseMode: models.ParseModeHTML,
			})
			return
		}

		_ = c.db.UpdateSessionModel(c.session.ID, newModel)
		c.session.Model = newModel
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("✔ Switched model to <code>%s</code> for project <b>%s</b>.", formatter.EscapeHTML(newModel), formatter.EscapeHTML(c.project)),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	var rows [][]models.InlineKeyboardButton
	for _, m := range c.cfg.Models {
		label := m.DisplayName
		if m.ID == c.session.Model {
			label = "✔ " + label
		}
		rows = append(rows, []models.InlineKeyboardButton{
			{
				Text:         label,
				CallbackData: fmt.Sprintf("set_model:%s", m.ID),
			},
		})
	}

	kb := &models.InlineKeyboardMarkup{InlineKeyboard: rows}
	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:      cc.ChatID,
		Text:        fmt.Sprintf("🤖 <b>Select Model for %s:</b>\nCurrent: <code>%s</code>", formatter.EscapeHTML(c.project), formatter.EscapeHTML(c.session.Model)),
		ParseMode:   models.ParseModeHTML,
		ReplyMarkup: kb,
	})
}

func (c *CommandHandler) cmdProject(ctx context.Context, cc CommandContext, args []string) {
	if len(args) == 0 {
		var lines []string
		for name, p := range c.cfg.Projects {
			cur := ""
			if name == c.project {
				cur = " (current)"
			}
			lines = append(lines, fmt.Sprintf("• <b>%s</b>%s: <code>%s</code>", formatter.EscapeHTML(name), cur, formatter.EscapeHTML(p.Path)))
		}
		msg := fmt.Sprintf("📂 <b>Configured Projects:</b>\n\n%s\n\n<i>Switch with /project &lt;name&gt;</i>", strings.Join(lines, "\n"))
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      msg,
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	target := args[0]
	pCfg, exists := c.cfg.Projects[target]
	if !exists {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("❌ Unknown project <code>%s</code>. Use /project to list available projects.", formatter.EscapeHTML(target)),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	defModel := pCfg.DefaultModel
	if defModel == "" && len(c.cfg.Models) > 0 {
		defModel = c.cfg.Models[0].ID
	}
	sess, err := c.db.GetOrCreateSession(target, defModel, c.cfg.Defaults.Verbosity)
	if err != nil {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID: cc.ChatID,
			Text:   fmt.Sprintf("Failed to load project session: %v", err),
		})
		return
	}

	c.SetSession(sess, target)
	if c.runner != nil {
		c.runner.SetAutoApprove(pCfg.AutoApprove || c.cfg.Defaults.AutoApprove)
		_ = c.runner.Start(pCfg.Path, sess.Model, sess.ConversationID)
	}

	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      fmt.Sprintf("📂 <b>Switched to project %s</b>\nPath: <code>%s</code>\nModel: <code>%s</code>", formatter.EscapeHTML(target), formatter.EscapeHTML(pCfg.Path), formatter.EscapeHTML(sess.Model)),
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdAutoApprove(ctx context.Context, cc CommandContext, args []string) {
	if !c.requireOwner(ctx, cc) {
		return
	}
	if len(args) == 0 {
		status := "Disabled"
		if c.runner != nil && c.runner.IsAutoApprove() {
			status = "Enabled"
		}
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("⚡ <b>Auto-Approve:</b> %s\n\n<i>Use <code>/autoapprove on</code> or <code>/autoapprove off</code> to change.</i>", status),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	mode := strings.ToLower(args[0])
	enabled := mode == "on" || mode == "true" || mode == "1" || mode == "enable" || mode == "yes"
	if c.runner != nil {
		c.runner.SetAutoApprove(enabled)
	}

	statusText := "Disabled"
	if enabled {
		statusText = "Enabled (tool permissions will be granted automatically)"
	}

	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      fmt.Sprintf("⚡ <b>Auto-Approve set to:</b> %s", statusText),
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdNew(ctx context.Context, cc CommandContext) {
	pCfg := c.cfg.Projects[c.project]
	defModel := c.session.Model
	sess, err := c.db.ResetSession(c.project, defModel, c.session.Verbosity)
	if err != nil {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID: cc.ChatID,
			Text:   fmt.Sprintf("Failed to reset session: %v", err),
		})
		return
	}

	c.SetSession(sess, c.project)
	if c.runner != nil {
		_ = c.runner.Start(pCfg.Path, sess.Model, "")
	}

	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      fmt.Sprintf("✨ <b>Started fresh session for project %s.</b>", formatter.EscapeHTML(c.project)),
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdGet(ctx context.Context, cc CommandContext, args []string) {
	if len(args) == 0 {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      "Usage: <code>/get &lt;path&gt;</code> (e.g. <code>/get README.md</code>)",
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	reqPath := args[0]
	pCfg := c.cfg.Projects[c.project]
	maxSize := int64(c.cfg.Limits.MaxFileSizeMB) * 1024 * 1024
	if maxSize <= 0 {
		maxSize = 50 * 1024 * 1024
	}

	absPath, err := media.ValidateGetPath(pCfg.Path, reqPath, maxSize)
	if err != nil {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("❌ <b>Get rejected:</b> %s", formatter.EscapeHTML(err.Error())),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	f, err := os.Open(absPath)
	if err != nil {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("❌ <b>Could not open file:</b> %v", err),
			ParseMode: models.ParseModeHTML,
		})
		return
	}
	defer f.Close()

	if c.b == nil {
		return
	}

	filename := filepath.Base(absPath)
	_, err = c.b.SendDocument(ctx, &bot.SendDocumentParams{
		ChatID:   cc.ChatID,
		Document: &models.InputFileUpload{Filename: filename, Data: f},
		Caption:  filename,
	})
	if err != nil {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("❌ <b>Failed sending file:</b> %v", err),
			ParseMode: models.ParseModeHTML,
		})
	}
}

func (c *CommandHandler) cmdSetVerbosity(ctx context.Context, cc CommandContext, v string) {
	_ = c.db.UpdateSessionVerbosity(c.session.ID, v)
	c.session.Verbosity = v
	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      fmt.Sprintf("✔ Verbosity set to <b>%s</b> for project <b>%s</b>.", v, formatter.EscapeHTML(c.project)),
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdUser(ctx context.Context, cc CommandContext, args []string) {
	if !c.requireOwner(ctx, cc) {
		return
	}
	if len(args) == 0 || strings.EqualFold(args[0], "list") {
		users, err := c.db.ListAllowedUsers()
		if err != nil {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID: cc.ChatID,
				Text:   fmt.Sprintf("❌ Failed to list allowed users: %v", err),
			})
			return
		}
		var lines []string
		lines = append(lines, fmt.Sprintf("• <code>%d</code> <i>(owner)</i>", c.ownerID))
		for _, u := range users {
			prefix := "@"
			if _, err := strconv.ParseInt(u.Identifier, 10, 64); err == nil {
				prefix = ""
			}
			lines = append(lines, fmt.Sprintf("• <code>%s%s</code>", prefix, formatter.EscapeHTML(u.Identifier)))
		}
		msg := fmt.Sprintf("👥 <b>Allowed Users:</b>\n%s\n\n<i>Use <code>/user add @username</code> or <code>/user remove @username</code>.</i>", strings.Join(lines, "\n"))
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      msg,
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	action := strings.ToLower(args[0])
	switch action {
	case "add":
		if len(args) < 2 {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      "Usage: <code>/user add &lt;@username|user_id&gt;</code>",
				ParseMode: models.ParseModeHTML,
			})
			return
		}
		norm, err := c.db.AddAllowedUser(args[1], cc.SenderID)
		if err != nil {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      fmt.Sprintf("❌ Failed to add user: %s", formatter.EscapeHTML(err.Error())),
				ParseMode: models.ParseModeHTML,
			})
			return
		}
		_ = c.db.LogAudit("user_allowed", fmt.Sprintf("identifier=%s by=%d", norm, cc.SenderID))
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("✔ Allowed user <code>%s</code>.", formatter.EscapeHTML(formatIdentifierDisplay(norm))),
			ParseMode: models.ParseModeHTML,
		})
	case "remove", "rm", "del", "delete":
		if len(args) < 2 {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      "Usage: <code>/user remove &lt;@username|user_id&gt;</code>",
				ParseMode: models.ParseModeHTML,
			})
			return
		}
		removed, err := c.db.RemoveAllowedUser(args[1])
		if err != nil {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      fmt.Sprintf("❌ Failed to remove user: %s", formatter.EscapeHTML(err.Error())),
				ParseMode: models.ParseModeHTML,
			})
			return
		}
		norm := db.NormalizeUserIdentifier(args[1])
		if !removed {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      fmt.Sprintf("ℹ️ User <code>%s</code> was not on the allowlist.", formatter.EscapeHTML(formatIdentifierDisplay(norm))),
				ParseMode: models.ParseModeHTML,
			})
			return
		}
		_ = c.db.LogAudit("user_removed", fmt.Sprintf("identifier=%s by=%d", norm, cc.SenderID))
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("🗑 Removed user <code>%s</code> from allowlist.", formatter.EscapeHTML(formatIdentifierDisplay(norm))),
			ParseMode: models.ParseModeHTML,
		})
	default:
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      "Usage: <code>/user [list|add|remove] &lt;@username|user_id&gt;</code>",
			ParseMode: models.ParseModeHTML,
		})
	}
}

func (c *CommandHandler) cmdGroup(ctx context.Context, cc CommandContext, args []string) {
	if !c.requireOwner(ctx, cc) {
		return
	}
	if len(args) == 0 || strings.EqualFold(args[0], "list") {
		groups, err := c.db.ListAllowedGroups()
		if err != nil {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID: cc.ChatID,
				Text:   fmt.Sprintf("❌ Failed to list allowed groups: %v", err),
			})
			return
		}
		var msg string
		if len(groups) == 0 {
			msg = fmt.Sprintf("💬 <b>Allowed Groups:</b> <i>None</i>\n\n<i>Run <code>/group add</code> inside a group, or <code>/group add &lt;chat_id&gt;</code>.\nCurrent chat ID: <code>%d</code></i>", cc.ChatID)
		} else {
			var lines []string
			for _, g := range groups {
				if g.Title != "" {
					lines = append(lines, fmt.Sprintf("• <b>%s</b> (<code>%d</code>)", formatter.EscapeHTML(g.Title), g.ChatID))
				} else {
					lines = append(lines, fmt.Sprintf("• <code>%d</code>", g.ChatID))
				}
			}
			msg = fmt.Sprintf("💬 <b>Allowed Groups:</b>\n%s\n\n<i>Current chat ID: <code>%d</code></i>", strings.Join(lines, "\n"), cc.ChatID)
		}
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      msg,
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	action := strings.ToLower(args[0])
	switch action {
	case "add":
		targetID, title, ok := c.resolveGroupTarget(ctx, cc, args[1:])
		if !ok {
			return
		}
		if err := c.db.AddAllowedGroup(targetID, title, cc.SenderID); err != nil {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      fmt.Sprintf("❌ Failed to allow group: %s", formatter.EscapeHTML(err.Error())),
				ParseMode: models.ParseModeHTML,
			})
			return
		}
		_ = c.db.LogAudit("group_allowed", fmt.Sprintf("chat_id=%d title=%q by=%d", targetID, title, cc.SenderID))
		label := fmt.Sprintf("<code>%d</code>", targetID)
		if title != "" {
			label = fmt.Sprintf("<b>%s</b> (<code>%d</code>)", formatter.EscapeHTML(title), targetID)
		}
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("✔ Allowed group %s.", label),
			ParseMode: models.ParseModeHTML,
		})
	case "remove", "rm", "del", "delete":
		targetID, _, ok := c.resolveGroupTarget(ctx, cc, args[1:])
		if !ok {
			return
		}
		removed, err := c.db.RemoveAllowedGroup(targetID)
		if err != nil {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      fmt.Sprintf("❌ Failed to remove group: %s", formatter.EscapeHTML(err.Error())),
				ParseMode: models.ParseModeHTML,
			})
			return
		}
		if !removed {
			_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
				ChatID:    cc.ChatID,
				Text:      fmt.Sprintf("ℹ️ Group <code>%d</code> was not on the allowlist.", targetID),
				ParseMode: models.ParseModeHTML,
			})
			return
		}
		_ = c.db.LogAudit("group_removed", fmt.Sprintf("chat_id=%d by=%d", targetID, cc.SenderID))
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("🗑 Removed group <code>%d</code> from allowlist.", targetID),
			ParseMode: models.ParseModeHTML,
		})
	default:
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      "Usage: <code>/group [list|add|remove] [chat_id]</code>",
			ParseMode: models.ParseModeHTML,
		})
	}
}

func (c *CommandHandler) resolveGroupTarget(ctx context.Context, cc CommandContext, rest []string) (int64, string, bool) {
	if len(rest) == 0 {
		if cc.ChatType == models.ChatTypeGroup || cc.ChatType == models.ChatTypeSupergroup {
			return cc.ChatID, cc.ChatTitle, true
		}
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      "Usage: Run <code>/group add</code> inside a group, or pass a group ID: <code>/group add -1001234567890</code>",
			ParseMode: models.ParseModeHTML,
		})
		return 0, "", false
	}

	parsed, err := strconv.ParseInt(rest[0], 10, 64)
	if err != nil || parsed == 0 {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("❌ Invalid group chat ID <code>%s</code>.", formatter.EscapeHTML(rest[0])),
			ParseMode: models.ParseModeHTML,
		})
		return 0, "", false
	}
	title := ""
	if parsed == cc.ChatID {
		title = cc.ChatTitle
	}
	return parsed, title, true
}

func (c *CommandHandler) cmdAllowlist(ctx context.Context, cc CommandContext) {
	if !c.requireOwner(ctx, cc) {
		return
	}
	users, _ := c.db.ListAllowedUsers()
	groups, _ := c.db.ListAllowedGroups()

	var userLines []string
	userLines = append(userLines, fmt.Sprintf("• <code>%d</code> <i>(owner)</i>", c.ownerID))
	for _, u := range users {
		userLines = append(userLines, fmt.Sprintf("• <code>%s</code>", formatter.EscapeHTML(formatIdentifierDisplay(u.Identifier))))
	}

	var groupLines []string
	if len(groups) == 0 {
		groupLines = append(groupLines, "• <i>None</i>")
	} else {
		for _, g := range groups {
			if g.Title != "" {
				groupLines = append(groupLines, fmt.Sprintf("• <b>%s</b> (<code>%d</code>)", formatter.EscapeHTML(g.Title), g.ChatID))
			} else {
				groupLines = append(groupLines, fmt.Sprintf("• <code>%d</code>", g.ChatID))
			}
		}
	}

	msg := fmt.Sprintf("🔐 <b>Allowlist Summary</b>\n\n<b>Users:</b>\n%s\n\n<b>Groups:</b>\n%s\n\n<i>Current chat ID: <code>%d</code></i>",
		strings.Join(userLines, "\n"),
		strings.Join(groupLines, "\n"),
		cc.ChatID,
	)
	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      msg,
		ParseMode: models.ParseModeHTML,
	})
}

func (c *CommandHandler) cmdSendTo(ctx context.Context, cc CommandContext, rawText string) {
	if !c.requireOwner(ctx, cc) {
		return
	}
	fields := strings.Fields(rawText)
	if len(fields) < 3 {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      "Usage: <code>/sendto &lt;chat_id|group_title&gt; &lt;message&gt;</code>",
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	targetToken := fields[1]
	// Extract the message body preserving spacing/newlines after the target token.
	idx := strings.Index(rawText, targetToken)
	body := ""
	if idx != -1 {
		body = strings.TrimSpace(rawText[idx+len(targetToken):])
	}
	if body == "" {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      "Usage: <code>/sendto &lt;chat_id|group_title&gt; &lt;message&gt;</code>",
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	var targetChatID int64
	if parsed, err := strconv.ParseInt(targetToken, 10, 64); err == nil {
		targetChatID = parsed
	} else {
		groups, err := c.db.ListAllowedGroups()
		if err == nil {
			for _, g := range groups {
				if g.Title != "" && strings.EqualFold(g.Title, targetToken) {
					targetChatID = g.ChatID
					break
				}
			}
		}
	}

	if targetChatID == 0 {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("❌ Could not resolve allowed chat <code>%s</code>.", formatter.EscapeHTML(targetToken)),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	allowed := targetChatID == c.ownerID
	if !allowed {
		if ok, _ := c.db.IsAllowedGroup(targetChatID); ok {
			allowed = true
		} else if ok, _ := c.db.IsAllowedUser("", targetChatID); ok {
			allowed = true
		}
	}
	if !allowed {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("⛔ Chat <code>%d</code> is not in the allowlist. Add it with <code>/group add %d</code> or <code>/user add %d</code> first.", targetChatID, targetChatID, targetChatID),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	if _, err := c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID: targetChatID,
		Text:   body,
	}); err != nil {
		_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
			ChatID:    cc.ChatID,
			Text:      fmt.Sprintf("❌ Failed sending message to <code>%d</code>: %v", targetChatID, err),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	_ = c.db.LogAudit("command_sendto", fmt.Sprintf("target=%d by=%d", targetChatID, cc.SenderID))
	_, _ = c.sendMessage(ctx, &bot.SendMessageParams{
		ChatID:    cc.ChatID,
		Text:      fmt.Sprintf("✔ Sent message to <code>%d</code>.", targetChatID),
		ParseMode: models.ParseModeHTML,
	})
}

func formatIdentifierDisplay(norm string) string {
	if _, err := strconv.ParseInt(norm, 10, 64); err == nil {
		return norm
	}
	return "@" + norm
}
