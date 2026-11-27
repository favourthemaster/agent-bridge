package telegram

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent-bridge/internal/activity"
	"agent-bridge/internal/config"
	"agent-bridge/internal/db"
	"agent-bridge/internal/formatter"
	"agent-bridge/internal/media"
	"agent-bridge/internal/parser"
	"agent-bridge/internal/redact"
	"agent-bridge/internal/runner"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

type BridgeBot struct {
	b             *bot.Bot
	cfg           *config.Config
	db            *db.DB
	runner        runner.Runner
	queue         queueManagerInterface
	redactor      *redact.Redactor
	commands      *CommandHandler
	approvals     *ApprovalManager
	actionTicker  *ActionTicker
	outboxWatcher *media.OutboxWatcher
	batcher       *media.AlbumBatcher

	botID       int64
	botUsername string

	curProject   string
	curSession   *db.SessionRecord
	activeChatID int64

	activeCard      *activity.Card
	cardDebouncer   *activity.Debouncer
	cardMessageID   int
	isFirstCardSend bool

	// Live streaming state
	streamMessageID int
	streamBuf       strings.Builder
	streamLastEdit  time.Time
	streamTimer     *time.Timer
	streamDirty     bool
	streamMu        sync.Mutex

	turnStartTime  time.Time
	longTaskStopCh chan struct{}

	mu sync.Mutex
}

type queueManagerInterface interface {
	Submit(userID int64, text, filesJSON string) (EnqueueResult, error)
	SubmitForChat(chatID, userID int64, text, filesJSON string) (EnqueueResult, error)
	DrainNext() (*db.QueueItem, error)
	PendingCount() (int, error)
	Clear() (int, error)
	SetSessionID(id string)
}

type EnqueueResult struct {
	Queued     bool
	AheadCount int
	MessageID  int64
}

// QueueAdapter adapts internal/queue.Manager to queueManagerInterface.
type QueueAdapter struct {
	SubmitFn        func(userID int64, text, filesJSON string) (EnqueueResult, error)
	SubmitForChatFn func(chatID, userID int64, text, filesJSON string) (EnqueueResult, error)
	DrainNextFn     func() (*db.QueueItem, error)
	PendingCountFn  func() (int, error)
	ClearFn         func() (int, error)
	SetSessionIDFn  func(id string)
}

func (q *QueueAdapter) Submit(userID int64, text, filesJSON string) (EnqueueResult, error) {
	return q.SubmitFn(userID, text, filesJSON)
}

func (q *QueueAdapter) SubmitForChat(chatID, userID int64, text, filesJSON string) (EnqueueResult, error) {
	if q.SubmitForChatFn != nil {
		return q.SubmitForChatFn(chatID, userID, text, filesJSON)
	}
	return q.SubmitFn(userID, text, filesJSON)
}

func (q *QueueAdapter) DrainNext() (*db.QueueItem, error) {
	return q.DrainNextFn()
}

func (q *QueueAdapter) PendingCount() (int, error) {
	return q.PendingCountFn()
}

func (q *QueueAdapter) Clear() (int, error) {
	return q.ClearFn()
}

func (q *QueueAdapter) SetSessionID(id string) {
	if q.SetSessionIDFn != nil {
		q.SetSessionIDFn(id)
	}
}

func NewBridgeBot(
	cfg *config.Config,
	database *db.DB,
	r runner.Runner,
	q queueManagerInterface,
) (*BridgeBot, error) {
	if err := database.SeedAllowlist(cfg.Telegram.AllowedUsernames, cfg.Telegram.AllowedGroups, cfg.Telegram.AllowedUserID); err != nil {
		return nil, fmt.Errorf("seeding allowlist: %w", err)
	}

	bb := &BridgeBot{
		cfg:          cfg,
		db:           database,
		runner:       r,
		queue:        q,
		redactor:     redact.New(),
		curProject:   cfg.Defaults.Project,
		activeChatID: cfg.Telegram.AllowedUserID,
	}

	// Determine starting project
	if bb.curProject == "" {
		for name := range cfg.Projects {
			bb.curProject = name
			break
		}
	}
	pCfg := cfg.Projects[bb.curProject]
	defModel := pCfg.DefaultModel
	if defModel == "" && len(cfg.Models) > 0 {
		defModel = cfg.Models[0].ID
	}

	sess, err := database.GetOrCreateSession(bb.curProject, defModel, cfg.Defaults.Verbosity)
	if err != nil {
		return nil, fmt.Errorf("loading initial session: %w", err)
	}
	bb.curSession = sess
	if q != nil {
		q.SetSessionID(sess.ID)
	}

	// Configure initial auto-approve state on runner
	r.SetAutoApprove(pCfg.AutoApprove || cfg.Defaults.AutoApprove)

	// Initialize Bot client
	opts := []bot.Option{
		bot.WithMiddlewares(DynamicAuthMiddleware(cfg.Telegram.AllowedUserID, database)),
		bot.WithDefaultHandler(bb.handleUpdate),
	}

	b, err := bot.New(cfg.Telegram.BotToken, opts...)
	if err != nil {
		return nil, fmt.Errorf("initializing telegram bot: %w", err)
	}
	bb.b = b

	bb.actionTicker = NewActionTicker(b, cfg.Telegram.AllowedUserID)
	bb.approvals = NewApprovalManager(b, database, r, cfg.Telegram.AllowedUserID)
	bb.commands = NewCommandHandler(b, cfg, database, r, cfg.Telegram.AllowedUserID, sess, bb.curProject)
	bb.commands.SetOnSessionChange(func(newSess *db.SessionRecord, proj string) {
		bb.mu.Lock()
		bb.curSession = newSess
		bb.curProject = proj
		bb.mu.Unlock()
		if bb.queue != nil && newSess != nil {
			bb.queue.SetSessionID(newSess.ID)
		}
	})

	// Album batcher (2 seconds debounce, scoped per chat/media group)
	bb.batcher = media.NewScopedAlbumBatcher(2*time.Second, func(batch media.BatchReady) {
		prompt := media.BuildPromptForFiles(batch.Caption, batch.Files)
		if strings.TrimSpace(batch.PromptPrefix) != "" {
			prompt = batch.PromptPrefix + "\n\n" + prompt
		}
		chatID := batch.ChatID
		if chatID == 0 {
			chatID = bb.cfg.Telegram.AllowedUserID
		}
		senderID := batch.SenderID
		if senderID == 0 {
			senderID = bb.cfg.Telegram.AllowedUserID
		}
		bb.submitInstructionForChat(chatID, senderID, prompt)
	})

	// Start outbox watcher for active project
	bb.initOutboxWatcher(pCfg.Path)

	// Prune old inbox files on startup
	retention := cfg.Limits.InboxRetentionDays
	if retention <= 0 {
		retention = 7
	}
	_, _ = media.PruneInbox(pCfg.Path, retention)

	// Wire runner events
	r.OnEvent(bb.handleRunnerEvent)

	return bb, nil
}

func (bb *BridgeBot) getActiveChatID() int64 {
	bb.mu.Lock()
	defer bb.mu.Unlock()
	if bb.activeChatID != 0 {
		return bb.activeChatID
	}
	return bb.cfg.Telegram.AllowedUserID
}

func (bb *BridgeBot) setActiveChatID(chatID int64) {
	if chatID == 0 {
		chatID = bb.cfg.Telegram.AllowedUserID
	}
	bb.mu.Lock()
	bb.activeChatID = chatID
	bb.mu.Unlock()
}

func (bb *BridgeBot) Start(ctx context.Context) error {
	if me, err := bb.b.GetMe(ctx); err == nil && me != nil {
		bb.mu.Lock()
		bb.botID = me.ID
		if me.Username != "" {
			bb.botUsername = me.Username
		}
		bb.mu.Unlock()
		if me.Username != "" {
			bb.commands.SetBotUsername(me.Username)
		}
	}

	// Register commands in Telegram menu
	_ = bb.registerCommands(ctx)

	// Send silent session connected notice
	_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:              bb.cfg.Telegram.AllowedUserID,
		Text:                fmt.Sprintf("🟢 <b>Bridge connected</b> · Project: <b>%s</b> · Model: <code>%s</code>", formatter.EscapeHTML(bb.curProject), formatter.EscapeHTML(bb.curSession.Model)),
		ParseMode:           models.ParseModeHTML,
		DisableNotification: true,
	})

	// Start runner with initial session
	pCfg := bb.cfg.Projects[bb.curProject]
	_ = bb.runner.Start(pCfg.Path, bb.curSession.Model, bb.curSession.ConversationID)

	// Auto-drain any pending queue items from previous run
	go bb.drainNextQueuedAfter(1*time.Second, "Startup")

	bb.b.Start(ctx)
	return nil
}

func (bb *BridgeBot) registerCommands(ctx context.Context) error {
	cmds := []models.BotCommand{
		{Command: "status", Description: "Show bridge status, project, and model"},
		{Command: "project", Description: "Switch or view active project"},
		{Command: "new", Description: "Start a fresh session in the project"},
		{Command: "stop", Description: "Interrupt current task"},
		{Command: "model", Description: "Switch AI model"},
		{Command: "queue", Description: "View or clear instruction queue"},
		{Command: "get", Description: "Download a file from the project"},
		{Command: "autoapprove", Description: "Toggle unattended auto-approval mode"},
		{Command: "user", Description: "Manage allowed usernames/IDs"},
		{Command: "group", Description: "Manage allowed group chats"},
		{Command: "allowlist", Description: "Show allowed users and groups"},
		{Command: "sendto", Description: "Send a message to an allowed chat"},
		{Command: "quiet", Description: "Set progress verbosity to quiet"},
		{Command: "normal", Description: "Set progress verbosity to normal"},
		{Command: "verbose", Description: "Set progress verbosity to verbose"},
		{Command: "help", Description: "List all commands"},
	}
	_, err := bb.b.SetMyCommands(ctx, &bot.SetMyCommandsParams{
		Commands: cmds,
	})
	return err
}

func (bb *BridgeBot) initOutboxWatcher(projectPath string) {
	if bb.outboxWatcher != nil {
		_ = bb.outboxWatcher.Stop()
	}

	ow, err := media.NewOutboxWatcher(projectPath, 2*time.Second, func(path string, cat media.FileCategory) error {
		return bb.sendFileToTelegram(path, cat)
	})
	if err == nil {
		bb.outboxWatcher = ow
	}
}

func (bb *BridgeBot) sendFileToTelegram(path string, cat media.FileCategory) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	targetChat := bb.getActiveChatID()

	// If file is .txt or .md and under 4KB, send as text message rather than document attachment
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".txt" || ext == ".md" {
		fi, err := os.Stat(path)
		if err == nil && fi.Size() > 0 && fi.Size() < 4096 {
			data, readErr := os.ReadFile(path)
			if readErr == nil {
				text := strings.TrimSpace(string(data))
				if text != "" {
					_, err = bb.b.SendMessage(ctx, &bot.SendMessageParams{
						ChatID:    targetChat,
						Text:      fmt.Sprintf("📢 <b>Progress:</b>\n%s", formatter.EscapeHTML(text)),
						ParseMode: models.ParseModeHTML,
					})
					return err
				}
			}
		}
	}

	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	filename := filepath.Base(path)
	inputUpload := &models.InputFileUpload{
		Filename: filename,
		Data:     f,
	}

	switch cat {
	case media.CategoryPhoto:
		_, err = bb.b.SendPhoto(ctx, &bot.SendPhotoParams{
			ChatID:  targetChat,
			Photo:   inputUpload,
			Caption: filename,
		})
	case media.CategoryAudio:
		_, err = bb.b.SendAudio(ctx, &bot.SendAudioParams{
			ChatID:  targetChat,
			Audio:   inputUpload,
			Caption: filename,
		})
	case media.CategoryVideo:
		_, err = bb.b.SendVideo(ctx, &bot.SendVideoParams{
			ChatID:  targetChat,
			Video:   inputUpload,
			Caption: filename,
		})
	default:
		_, err = bb.b.SendDocument(ctx, &bot.SendDocumentParams{
			ChatID:   targetChat,
			Document: inputUpload,
			Caption:  filename,
		})
	}
	return err
}

func (bb *BridgeBot) handleUpdate(ctx context.Context, b *bot.Bot, update *models.Update) {
	// Persist update ID
	_ = bb.db.SetHandledUpdateID(update.ID)

	// Callback queries (buttons)
	if update.CallbackQuery != nil {
		bb.handleCallback(ctx, update.CallbackQuery)
		return
	}

	if update.Message == nil {
		return
	}

	msg := update.Message
	chatID := msg.Chat.ID
	if chatID == 0 {
		chatID = bb.cfg.Telegram.AllowedUserID
	}
	var senderID int64
	if msg.From != nil {
		senderID = msg.From.ID
	}

	// Keep group title fresh in DB when receiving activity in an allowed group
	if (msg.Chat.Type == models.ChatTypeGroup || msg.Chat.Type == models.ChatTypeSupergroup) && msg.Chat.Title != "" {
		if ok, _ := bb.db.IsAllowedGroup(chatID); ok {
			_ = bb.db.AddAllowedGroup(chatID, msg.Chat.Title, senderID)
		}
	}

	// Check for slash commands (including /cmd@botusername)
	if msg.Text != "" && strings.HasPrefix(strings.TrimSpace(msg.Text), "/") {
		if isCommandForOtherBot(msg.Text, bb.getBotUsername()) {
			return
		}
		if bb.commands.HandleCommandWithContext(ctx, CommandContext{
			ChatID:    chatID,
			ChatType:  msg.Chat.Type,
			ChatTitle: msg.Chat.Title,
			SenderID:  senderID,
		}, msg.Text) {
			return
		}
	}

	bb.mu.Lock()
	projectPath := bb.cfg.Projects[bb.curProject].Path
	bb.mu.Unlock()

	promptPrefix := bb.buildMessagePrefix(ctx, msg, projectPath)
	batchKey := buildMediaBatchKey(chatID, msg.MediaGroupID)

	// Check for voice note / audio / photo / video / document
	if msg.Voice != nil {
		bb.downloadAndQueueMedia(ctx, chatID, senderID, batchKey, promptPrefix, msg.Voice.FileID, fmt.Sprintf("voice_%d.ogg", msg.ID), msg.Caption, true)
		return
	}
	if msg.Audio != nil {
		name := msg.Audio.FileName
		if name == "" {
			name = fmt.Sprintf("audio_%d.mp3", msg.ID)
		}
		bb.downloadAndQueueMedia(ctx, chatID, senderID, batchKey, promptPrefix, msg.Audio.FileID, name, msg.Caption, false)
		return
	}
	if len(msg.Photo) > 0 {
		photo := msg.Photo[len(msg.Photo)-1]
		bb.downloadAndQueueMedia(ctx, chatID, senderID, batchKey, promptPrefix, photo.FileID, fmt.Sprintf("photo_%d.jpg", msg.ID), msg.Caption, false)
		return
	}
	if msg.Video != nil {
		name := msg.Video.FileName
		if name == "" {
			name = fmt.Sprintf("video_%d.mp4", msg.ID)
		}
		bb.downloadAndQueueMedia(ctx, chatID, senderID, batchKey, promptPrefix, msg.Video.FileID, name, msg.Caption, false)
		return
	}
	if msg.Document != nil {
		name := msg.Document.FileName
		if name == "" {
			name = fmt.Sprintf("document_%d", msg.ID)
		}
		bb.downloadAndQueueMedia(ctx, chatID, senderID, batchKey, promptPrefix, msg.Document.FileID, name, msg.Caption, false)
		return
	}

	// Standard text instruction
	if msg.Text != "" {
		cleanText := stripLeadingBotMention(msg.Text, bb.getBotUsername())
		if cleanText == "" && strings.TrimSpace(promptPrefix) == "" {
			return
		}
		fullPrompt := cleanText
		if strings.TrimSpace(promptPrefix) != "" {
			if cleanText == "" {
				cleanText = "Respond to or help with the tagged message above."
			}
			fullPrompt = promptPrefix + "\n\n" + cleanText
		}
		bb.submitInstructionForChat(chatID, senderID, fullPrompt)
	}
}

// SilentReplyToken instructs the bridge to suppress sending any Telegram output for the turn.
const SilentReplyToken = "[[NO_REPLY]]"

var silentReplyTokens = []string{
	SilentReplyToken,
	"[NO_REPLY]",
	"NO_REPLY",
}

func normalizeSilentCandidate(text string) string {
	trimmed := strings.TrimSpace(text)
	return strings.Trim(trimmed, "`")
}

func isSilentReply(text string) bool {
	upper := strings.ToUpper(normalizeSilentCandidate(text))
	if upper == "" {
		return false
	}
	for _, tok := range silentReplyTokens {
		if upper == tok {
			return true
		}
	}
	return false
}

func isPotentialSilentReplyPrefix(text string) bool {
	upper := strings.ToUpper(normalizeSilentCandidate(text))
	if upper == "" {
		return true
	}
	for _, tok := range silentReplyTokens {
		if strings.HasPrefix(tok, upper) {
			return true
		}
	}
	return false
}

func (bb *BridgeBot) getBotID() int64 {
	bb.mu.Lock()
	defer bb.mu.Unlock()
	return bb.botID
}

func (bb *BridgeBot) getBotUsername() string {
	bb.mu.Lock()
	defer bb.mu.Unlock()
	return bb.botUsername
}

func isUsernameChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func containsBotMention(text, botUsername string) bool {
	if botUsername == "" || text == "" {
		return false
	}
	needle := "@" + strings.ToLower(botUsername)
	lower := strings.ToLower(text)
	offset := 0
	for {
		idx := strings.Index(lower[offset:], needle)
		if idx == -1 {
			return false
		}
		absIdx := offset + idx
		endIdx := absIdx + len(needle)
		beforeOK := absIdx == 0 || !isUsernameChar(lower[absIdx-1])
		afterOK := endIdx == len(lower) || !isUsernameChar(lower[endIdx])
		if beforeOK && afterOK {
			return true
		}
		offset = absIdx + len(needle)
	}
}

func messageMentionsBot(msg *models.Message, botUsername string) bool {
	if msg == nil {
		return false
	}
	return containsBotMention(msg.Text, botUsername) || containsBotMention(msg.Caption, botUsername)
}

func isReplyToBotMessage(reply *models.Message, botID int64, botUsername string) bool {
	if reply == nil || reply.From == nil {
		return false
	}
	if botID != 0 && reply.From.ID == botID {
		return true
	}
	return botUsername != "" && strings.EqualFold(reply.From.Username, botUsername)
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func isUntaggedGroupPrompt(prompt string) bool {
	return strings.Contains(prompt, "[Group: ") &&
		strings.Contains(prompt, "| Tagged: no |") &&
		strings.Contains(prompt, "| ReplyToBot: no]")
}

func groupReplyPolicyHint(botUsername string) string {
	botRef := "you"
	if botUsername != "" {
		botRef = "@" + botUsername
	}
	return fmt.Sprintf(
		"[Group policy: Reply only when %s is tagged, this replies to your message, or your response is genuinely needed—and NEVER when told not to reply. Otherwise, output exactly %s and nothing else (no tools, no commentary) to stay silent.]",
		botRef, SilentReplyToken,
	)
}

func isCommandForOtherBot(text, botUsername string) bool {
	if botUsername == "" {
		return false
	}
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return false
	}
	idx := strings.Index(fields[0], "@")
	if idx == -1 {
		return false
	}
	target := fields[0][idx+1:]
	return target != "" && !strings.EqualFold(target, botUsername)
}

func stripLeadingBotMention(text, botUsername string) string {
	trimmed := strings.TrimSpace(text)
	if botUsername == "" || trimmed == "" {
		return trimmed
	}
	mention := "@" + strings.ToLower(botUsername)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, mention) {
		rest := trimmed[len(mention):]
		if rest == "" || rest[0] == ' ' || rest[0] == '\n' || rest[0] == '\t' || rest[0] == ',' || rest[0] == ':' {
			return strings.TrimSpace(strings.TrimLeft(rest, ":,"))
		}
	}
	return trimmed
}

func buildMediaBatchKey(chatID int64, mediaGroupID string) string {
	if mediaGroupID != "" {
		return fmt.Sprintf("%d:%s", chatID, mediaGroupID)
	}
	return fmt.Sprintf("%d", chatID)
}

func formatTelegramUser(u *models.User, senderChat *models.Chat) string {
	if u != nil {
		name := strings.TrimSpace(strings.TrimSpace(u.FirstName + " " + u.LastName))
		var parts []string
		if name != "" {
			parts = append(parts, name)
		}
		if u.Username != "" {
			parts = append(parts, "@"+u.Username)
		}
		label := strings.Join(parts, " / ")
		if label == "" {
			label = fmt.Sprintf("user_%d", u.ID)
		}
		if u.IsBot {
			label += " (bot)"
		}
		return label
	}
	if senderChat != nil {
		if senderChat.Title != "" {
			return senderChat.Title
		}
		if senderChat.Username != "" {
			return "@" + senderChat.Username
		}
	}
	return "unknown"
}

func (bb *BridgeBot) buildMessagePrefix(ctx context.Context, msg *models.Message, projectPath string) string {
	var sections []string

	if msg.Chat.Type == models.ChatTypeGroup || msg.Chat.Type == models.ChatTypeSupergroup {
		groupName := msg.Chat.Title
		if groupName == "" {
			groupName = fmt.Sprintf("group_%d", msg.Chat.ID)
		}
		senderLabel := formatTelegramUser(msg.From, msg.SenderChat)
		botUsername := bb.getBotUsername()
		botID := bb.getBotID()
		tagged := messageMentionsBot(msg, botUsername)
		replyToBot := isReplyToBotMessage(msg.ReplyToMessage, botID, botUsername)

		header := fmt.Sprintf("[Group: %q | From: %s", groupName, senderLabel)
		if botUsername != "" {
			header += fmt.Sprintf(" | Bot: @%s", botUsername)
		}
		header += fmt.Sprintf(" | Tagged: %s | ReplyToBot: %s]", yesNo(tagged), yesNo(replyToBot))
		sections = append(sections, header)
		sections = append(sections, groupReplyPolicyHint(botUsername))
	}

	if msg.ReplyToMessage != nil {
		replyCtx := bb.formatReplyContext(ctx, msg.ReplyToMessage, msg.Quote, projectPath)
		if replyCtx != "" {
			sections = append(sections, replyCtx)
		}
	} else if msg.Quote != nil && strings.TrimSpace(msg.Quote.Text) != "" {
		sections = append(sections, fmt.Sprintf("[Quoted message excerpt:\n%s]", strings.TrimSpace(msg.Quote.Text)))
	}

	return strings.Join(sections, "\n")
}

func (bb *BridgeBot) formatReplyContext(ctx context.Context, reply *models.Message, quote *models.TextQuote, projectPath string) string {
	if reply == nil {
		return ""
	}

	sender := formatTelegramUser(reply.From, reply.SenderChat)
	var lines []string
	lines = append(lines, fmt.Sprintf("[Replying to tagged message from %s:", sender))

	if quote != nil && strings.TrimSpace(quote.Text) != "" {
		lines = append(lines, fmt.Sprintf("Quoted excerpt: %s", strings.TrimSpace(quote.Text)))
	}

	body := strings.TrimSpace(reply.Text)
	if body == "" {
		body = strings.TrimSpace(reply.Caption)
	}
	if body != "" {
		const maxReplyChars = 4000
		if len(body) > maxReplyChars {
			body = body[:maxReplyChars] + "... [truncated]"
		}
		lines = append(lines, body)
	}

	// If the tagged/replied message also contains media, save it to inbox so the agent can inspect it.
	if bb.b != nil && projectPath != "" {
		if savedPath := bb.saveReplyAttachment(ctx, reply, projectPath); savedPath != "" {
			lines = append(lines, fmt.Sprintf("Attached file in tagged message: %s", savedPath))
		}
	} else {
		if desc := describeReplyMedia(reply); desc != "" {
			lines = append(lines, desc)
		}
	}

	lines = append(lines, "]")
	return strings.Join(lines, "\n")
}

func describeReplyMedia(reply *models.Message) string {
	switch {
	case len(reply.Photo) > 0:
		return "Attached media in tagged message: photo"
	case reply.Document != nil:
		return fmt.Sprintf("Attached media in tagged message: document (%s)", reply.Document.FileName)
	case reply.Voice != nil:
		return "Attached media in tagged message: voice message"
	case reply.Audio != nil:
		return fmt.Sprintf("Attached media in tagged message: audio (%s)", reply.Audio.FileName)
	case reply.Video != nil:
		return fmt.Sprintf("Attached media in tagged message: video (%s)", reply.Video.FileName)
	default:
		return ""
	}
}

func (bb *BridgeBot) saveReplyAttachment(ctx context.Context, reply *models.Message, projectPath string) string {
	var fileID, filename string
	switch {
	case len(reply.Photo) > 0:
		fileID = reply.Photo[len(reply.Photo)-1].FileID
		filename = fmt.Sprintf("reply_photo_%d.jpg", reply.ID)
	case reply.Document != nil:
		fileID = reply.Document.FileID
		filename = reply.Document.FileName
		if filename == "" {
			filename = fmt.Sprintf("reply_document_%d", reply.ID)
		}
	case reply.Voice != nil:
		fileID = reply.Voice.FileID
		filename = fmt.Sprintf("reply_voice_%d.ogg", reply.ID)
	case reply.Audio != nil:
		fileID = reply.Audio.FileID
		filename = reply.Audio.FileName
		if filename == "" {
			filename = fmt.Sprintf("reply_audio_%d.mp3", reply.ID)
		}
	case reply.Video != nil:
		fileID = reply.Video.FileID
		filename = reply.Video.FileName
		if filename == "" {
			filename = fmt.Sprintf("reply_video_%d.mp4", reply.ID)
		}
	default:
		return ""
	}

	saved, err := bb.downloadToInbox(ctx, projectPath, fileID, filename)
	if err != nil {
		return describeReplyMedia(reply)
	}
	return fmt.Sprintf("%s (Type: %s, Size: %d bytes)", saved.Path, saved.MimeType, saved.Size)
}

func (bb *BridgeBot) submitInstruction(text string) {
	bb.submitInstructionForChat(bb.cfg.Telegram.AllowedUserID, bb.cfg.Telegram.AllowedUserID, text)
}

func (bb *BridgeBot) submitInstructionForChat(chatID, userID int64, text string) {
	if chatID == 0 {
		chatID = bb.cfg.Telegram.AllowedUserID
	}
	if userID == 0 {
		userID = bb.cfg.Telegram.AllowedUserID
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := bb.queue.SubmitForChat(chatID, userID, text, "")
	if err != nil {
		_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID: chatID,
			Text:   fmt.Sprintf("❌ Error submitting instruction: %v", err),
		})
		return
	}

	if res.Queued {
		if isUntaggedGroupPrompt(text) {
			return
		}
		var kb *models.InlineKeyboardMarkup
		if res.MessageID > 0 {
			kb = &models.InlineKeyboardMarkup{
				InlineKeyboard: [][]models.InlineKeyboardButton{
					{
						{Text: "⚡ Force Run Now", CallbackData: fmt.Sprintf("queue:force:%d", res.MessageID)},
						{Text: "🗑 Cancel", CallbackData: fmt.Sprintf("queue:cancel:%d", res.MessageID)},
					},
				},
			}
		}
		_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:              chatID,
			Text:                fmt.Sprintf("⏳ <i>Queued (%d ahead)</i>", res.AheadCount),
			ParseMode:           models.ParseModeHTML,
			DisableNotification: true,
			ReplyMarkup:         kb,
		})
		return
	}

	// Started directly: set active chat and setup activity card & typing indicator
	bb.startTurnForPrompt(chatID, text)
}

func (bb *BridgeBot) startTurnForPrompt(chatID int64, prompt string) {
	bb.setActiveChatID(chatID)
	bb.startTurnUIWithTyping(!isUntaggedGroupPrompt(prompt))
}

func (bb *BridgeBot) drainNextQueuedAfter(delay time.Duration, label string) {
	if delay > 0 {
		time.Sleep(delay)
	}
	if bb.queue == nil {
		return
	}
	item, err := bb.queue.DrainNext()
	if err != nil {
		log.Printf("[BridgeBot] Error draining queue (%s): %v", label, err)
	} else if item != nil {
		log.Printf("[BridgeBot] %s: drained queued item %d: %q", label, item.ID, item.Text)
		bb.startTurnForPrompt(item.ChatID, item.Text)
	}
}

func (bb *BridgeBot) startTurnUI() {
	bb.startTurnUIWithTyping(true)
}

func (bb *BridgeBot) startTurnUIWithTyping(startTyping bool) {
	targetChat := bb.getActiveChatID()

	bb.streamMu.Lock()
	if bb.streamTimer != nil {
		bb.streamTimer.Stop()
		bb.streamTimer = nil
	}
	bb.streamMessageID = 0
	bb.streamBuf.Reset()
	bb.streamLastEdit = time.Time{}
	bb.streamDirty = false
	bb.streamMu.Unlock()

	bb.mu.Lock()
	bb.activeCard = activity.NewCard(bb.curProject, bb.curSession.Model, bb.curSession.Verbosity)
	bb.cardMessageID = 0
	bb.isFirstCardSend = true
	bb.turnStartTime = time.Now()

	if bb.longTaskStopCh != nil {
		close(bb.longTaskStopCh)
	}
	stopCh := make(chan struct{})
	bb.longTaskStopCh = stopCh

	debounceInterval := time.Duration(bb.cfg.Limits.CardDebounceSeconds) * time.Second
	if debounceInterval <= 0 {
		debounceInterval = 3 * time.Second
	}

	bb.cardDebouncer = activity.NewDebouncer(bb.activeCard, debounceInterval, func(html string) error {
		return bb.renderCardUpdate(html)
	})
	bb.mu.Unlock()

	if startTyping && bb.actionTicker != nil {
		bb.actionTicker.StartInChat(targetChat)
	}

	// Task running longer than 10 minutes notice (repeats every 10 min, silent)
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case t := <-ticker.C:
				bb.mu.Lock()
				proj := bb.curProject
				start := bb.turnStartTime
				chatID := bb.activeChatID
				bb.mu.Unlock()
				if chatID == 0 {
					chatID = bb.cfg.Telegram.AllowedUserID
				}

				elapsed := t.Sub(start).Round(time.Minute)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
					ChatID:              chatID,
					Text:                fmt.Sprintf("⏳ <i>Task still running on <b>%s</b> (%s elapsed)</i>", formatter.EscapeHTML(proj), elapsed),
					ParseMode:           models.ParseModeHTML,
					DisableNotification: true,
				})
				cancel()
			}
		}
	}()
}

func (bb *BridgeBot) renderCardUpdate(html string) error {
	bb.mu.Lock()
	defer bb.mu.Unlock()

	trimmed := strings.TrimSpace(html)
	if trimmed == "" {
		return nil
	}

	targetChat := bb.activeChatID
	if targetChat == 0 {
		targetChat = bb.cfg.Telegram.AllowedUserID
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if bb.isFirstCardSend || bb.cardMessageID == 0 {
		bb.isFirstCardSend = false
		sent, err := bb.b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:              targetChat,
			Text:                trimmed,
			ParseMode:           models.ParseModeHTML,
			DisableNotification: true,
		})
		if err == nil && sent != nil {
			bb.cardMessageID = sent.ID
		}
		return err
	}

	_, err := bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
		ChatID:    targetChat,
		MessageID: bb.cardMessageID,
		Text:      trimmed,
		ParseMode: models.ParseModeHTML,
	})
	return err
}

func (bb *BridgeBot) handleStreamChunk(delta string) {
	bb.streamMu.Lock()
	defer bb.streamMu.Unlock()

	bb.streamBuf.WriteString(delta)
	bb.streamDirty = true

	now := time.Now()
	// Throttle edits to at most once every 750ms to respect Telegram rate limits
	if now.Sub(bb.streamLastEdit) >= 750*time.Millisecond {
		bb.flushStreamEditLocked()
	} else if bb.streamTimer == nil {
		wait := 750*time.Millisecond - now.Sub(bb.streamLastEdit)
		bb.streamTimer = time.AfterFunc(wait, func() {
			bb.streamMu.Lock()
			defer bb.streamMu.Unlock()
			bb.streamTimer = nil
			if bb.streamDirty {
				bb.flushStreamEditLocked()
			}
		})
	}
}

func (bb *BridgeBot) flushStreamEditLocked() {
	if !bb.streamDirty {
		return
	}

	raw := bb.streamBuf.String()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return
	}
	if bb.streamMessageID == 0 && isPotentialSilentReplyPrefix(trimmed) {
		return
	}

	bb.streamDirty = false
	bb.streamLastEdit = time.Now()

	safe := bb.redactor.Redact(raw)
	display := safe
	if len(display) > 3900 {
		display = display[:3900] + "\n\n<i>[Streaming...]</i>"
	}

	htmlText := formatter.MarkdownToHTML(display)
	targetChat := bb.getActiveChatID()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if bb.streamMessageID == 0 {
		sent, err := bb.b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:    targetChat,
			Text:      htmlText,
			ParseMode: models.ParseModeHTML,
		})
		if err == nil && sent != nil {
			bb.streamMessageID = sent.ID
		} else if err != nil {
			plain := formatter.StripHTML(display)
			sentPlain, errPlain := bb.b.SendMessage(ctx, &bot.SendMessageParams{
				ChatID: targetChat,
				Text:   plain,
			})
			if errPlain == nil && sentPlain != nil {
				bb.streamMessageID = sentPlain.ID
			}
		}
		return
	}

	_, err := bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
		ChatID:    targetChat,
		MessageID: bb.streamMessageID,
		Text:      htmlText,
		ParseMode: models.ParseModeHTML,
	})
	if err != nil {
		plain := formatter.StripHTML(display)
		_, _ = bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
			ChatID:    targetChat,
			MessageID: bb.streamMessageID,
			Text:      plain,
		})
	}
}

func (bb *BridgeBot) handleRunnerEvent(ev parser.ParsedEvent) {
	targetChat := bb.getActiveChatID()

	switch ev.Type {
	case parser.EventAssistantChunk:
		bb.handleStreamChunk(ev.Text)

	case parser.EventToolStart:
		if bb.actionTicker != nil {
			bb.actionTicker.StartInChat(targetChat)
		}
		bb.mu.Lock()
		if bb.activeCard != nil {
			bb.activeCard.AddOrUpdateStep(ev.ID, ev.Text, activity.StepRunning, 0, 0, "")
		}
		deb := bb.cardDebouncer
		bb.mu.Unlock()

		if deb != nil {
			deb.Trigger()
		}

	case parser.EventToolEnd:
		bb.mu.Lock()
		if bb.activeCard != nil {
			status := activity.StepDone
			if !ev.Ok {
				status = activity.StepFailed
			}
			dur := time.Duration(ev.DurationMs) * time.Millisecond
			bb.activeCard.AddOrUpdateStep(ev.ID, ev.Text, status, dur, ev.ExitCode, ev.StderrTail)
		}
		deb := bb.cardDebouncer
		bb.mu.Unlock()

		if deb != nil {
			deb.Trigger()
		}

	case parser.EventApprovalReq:
		if bb.runner.IsAutoApprove() {
			_ = bb.runner.SendApprovalResponse(true)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
				ChatID:              targetChat,
				Text:                fmt.Sprintf("⚡ <i>Auto-Approved:</i> <code>%s</code>", formatter.EscapeHTML(ev.Text)),
				ParseMode:           models.ParseModeHTML,
				DisableNotification: true,
			})
			return
		}

		if bb.actionTicker != nil {
			bb.actionTicker.Stop()
		}
		bb.mu.Lock()
		deb := bb.cardDebouncer
		bb.mu.Unlock()
		if deb != nil {
			deb.Flush()
		}

		timeout := time.Duration(bb.cfg.Limits.ApprovalTimeoutMinutes) * time.Minute
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = bb.approvals.RequestApprovalInChat(ctx, targetChat, bb.curSession.ID, ev.ID, ev.Text, timeout)

	case parser.EventPromptReady:
		bb.finishTurn(ev.Text, ev.Thinking)

	case parser.EventError:
		if bb.actionTicker != nil {
			bb.actionTicker.Stop()
		}
		bb.streamMu.Lock()
		if bb.streamTimer != nil {
			bb.streamTimer.Stop()
			bb.streamTimer = nil
		}
		bb.streamMessageID = 0
		bb.streamBuf.Reset()
		bb.streamDirty = false
		bb.streamMu.Unlock()

		bb.mu.Lock()
		if bb.longTaskStopCh != nil {
			close(bb.longTaskStopCh)
			bb.longTaskStopCh = nil
		}
		if bb.activeCard != nil {
			bb.activeCard.MarkDone("Failed")
		}
		deb := bb.cardDebouncer
		bb.mu.Unlock()
		if deb != nil {
			deb.Flush()
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:              targetChat,
			Text:                fmt.Sprintf("⚠️ <b>Runner Alert</b>: %s", formatter.EscapeHTML(ev.Text)),
			ParseMode:           models.ParseModeHTML,
			DisableNotification: false,
		})

		// Drain next waiting message so queue does not deadlock
		go bb.drainNextQueuedAfter(300*time.Millisecond, "RunnerError")
	}
}

func (bb *BridgeBot) finishTurn(finalText, thinking string) {
	if bb.actionTicker != nil {
		bb.actionTicker.Stop()
	}

	targetChat := bb.getActiveChatID()

	bb.mu.Lock()
	if bb.longTaskStopCh != nil {
		close(bb.longTaskStopCh)
		bb.longTaskStopCh = nil
	}
	if bb.activeCard != nil {
		bb.activeCard.MarkDone("Done")
	}
	deb := bb.cardDebouncer
	bb.mu.Unlock()

	if deb != nil {
		deb.Flush()
	}

	bb.streamMu.Lock()
	if bb.streamTimer != nil {
		bb.streamTimer.Stop()
		bb.streamTimer = nil
	}
	streamMsgID := bb.streamMessageID
	bb.streamMessageID = 0
	bb.streamBuf.Reset()
	bb.streamDirty = false
	bb.streamMu.Unlock()

	if isSilentReply(finalText) {
		log.Printf("[BridgeBot] finishTurn: chat=%d suppressed silent reply", targetChat)
		if streamMsgID > 0 && bb.b != nil {
			delCtx, delCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = bb.b.DeleteMessage(delCtx, &bot.DeleteMessageParams{
				ChatID:    targetChat,
				MessageID: streamMsgID,
			})
			delCancel()
		}
		go bb.drainNextQueuedAfter(300*time.Millisecond, "SilentTurn")
		return
	}

	// Prepare outbound message
	rawAnswer := strings.TrimSpace(finalText)
	if rawAnswer == "" {
		rawAnswer = "Done."
	}

	// Redaction pass
	safeAnswer := bb.redactor.Redact(rawAnswer)

	// Extract images referenced in markdown or carousel blocks
	projectPath := ""
	if pCfg, ok := bb.cfg.Projects[bb.curProject]; ok {
		projectPath = pCfg.Path
	}
	extractedImgs, cleanedAnswer := extractImages(safeAnswer, projectPath)
	if len(extractedImgs) > 0 {
		safeAnswer = cleanedAnswer
	}

	// Build rich markdown message (preserving native GFM tables and formatting)
	richMarkdown := safeAnswer
	if strings.TrimSpace(thinking) != "" && bb.curSession.Verbosity != "quiet" {
		safeThinking := bb.redactor.Redact(thinking)
		traceHTML := formatter.FormatThinkingTrace(safeThinking)
		richMarkdown = traceHTML + "\n\n" + safeAnswer
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	log.Printf("[BridgeBot] finishTurn: chat=%d streamMsgID=%d, dispatching rich response (length: %d)", targetChat, streamMsgID, len(richMarkdown))

	// Try sending via RichMessage for native tables, headings, and 32KB capacity
	sentRich := false
	if streamMsgID > 0 {
		_, err := bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
			ChatID:    targetChat,
			MessageID: streamMsgID,
			RichMessage: &models.InputRichMessage{
				Markdown: richMarkdown,
			},
		})
		if err == nil {
			sentRich = true
		} else {
			log.Printf("[BridgeBot] EditMessageText with rich_message failed: %v", err)
		}
	}

	if !sentRich {
		_, err := bb.b.SendRichMessage(ctx, &bot.SendRichMessageParams{
			ChatID: targetChat,
			RichMessage: models.InputRichMessage{
				Markdown: richMarkdown,
			},
		})
		if err == nil {
			sentRich = true
		} else {
			log.Printf("[BridgeBot] SendRichMessage failed, falling back to chunked HTML: %v", err)
		}
	}

	// Fallback to traditional HTML chunks if RichMessage failed
	if !sentRich {
		formattedHTML := formatter.MarkdownToHTML(safeAnswer)
		if strings.TrimSpace(thinking) != "" && bb.curSession.Verbosity != "quiet" {
			safeThinking := bb.redactor.Redact(thinking)
			traceHTML := formatter.FormatThinkingTrace(safeThinking)
			formattedHTML = traceHTML + formattedHTML
		}

		chunks := formatter.SplitMessage(formattedHTML, 4000)
		if streamMsgID > 0 && len(chunks) > 0 {
			_, err := bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
				ChatID:    targetChat,
				MessageID: streamMsgID,
				Text:      chunks[0],
				ParseMode: models.ParseModeHTML,
			})
			if err != nil {
				plain := formatter.StripHTML(chunks[0])
				_, _ = bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
					ChatID:    targetChat,
					MessageID: streamMsgID,
					Text:      plain,
				})
			}

			for _, chunk := range chunks[1:] {
				_, err := bb.b.SendMessage(ctx, &bot.SendMessageParams{
					ChatID:    targetChat,
					Text:      chunk,
					ParseMode: models.ParseModeHTML,
				})
				if err != nil {
					plain := formatter.StripHTML(chunk)
					_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
						ChatID: targetChat,
						Text:   plain,
					})
				}
			}
		} else {
			for _, chunk := range chunks {
				_, err := bb.b.SendMessage(ctx, &bot.SendMessageParams{
					ChatID:    targetChat,
					Text:      chunk,
					ParseMode: models.ParseModeHTML,
				})
				if err != nil {
					plain := formatter.StripHTML(chunk)
					_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
						ChatID: targetChat,
						Text:   plain,
					})
				}
			}
		}
	}

	// Dispatch extracted images directly to Telegram as native photos / albums
	if len(extractedImgs) > 0 {
		bb.dispatchImages(ctx, targetChat, extractedImgs)
	}

	// Drain next message from queue if waiting
	go bb.drainNextQueuedAfter(300*time.Millisecond, "FinishTurn")
}

func (bb *BridgeBot) getCallbackChatID(cb *models.CallbackQuery) int64 {
	if cb != nil && cb.Message.Message != nil && cb.Message.Message.Chat.ID != 0 {
		return cb.Message.Message.Chat.ID
	}
	return bb.cfg.Telegram.AllowedUserID
}

func (bb *BridgeBot) handleCallback(ctx context.Context, cb *models.CallbackQuery) {
	data := cb.Data
	cbChatID := bb.getCallbackChatID(cb)

	// Handle approvals
	if strings.HasPrefix(data, "approve:") || strings.HasPrefix(data, "deny:") {
		msgID := 0
		if cb.Message.Message != nil {
			msgID = cb.Message.Message.ID
		}
		_ = bb.approvals.HandleCallback(ctx, cb.ID, data, cbChatID, msgID)
		return
	}

	// Handle model selection
	if strings.HasPrefix(data, "set_model:") {
		modelID := strings.TrimPrefix(data, "set_model:")
		_, _ = bb.b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: cb.ID})
		_ = bb.db.UpdateSessionModel(bb.curSession.ID, modelID)
		bb.curSession.Model = modelID

		msgID := 0
		if cb.Message.Message != nil {
			msgID = cb.Message.Message.ID
		}
		_, _ = bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
			ChatID:    cbChatID,
			MessageID: msgID,
			Text:      fmt.Sprintf("✔ Switched model to <code>%s</code> for project <b>%s</b>.", formatter.EscapeHTML(modelID), formatter.EscapeHTML(bb.curProject)),
			ParseMode: models.ParseModeHTML,
		})
		return
	}

	// Handle force run queued item
	if strings.HasPrefix(data, "queue:force:") {
		idStr := strings.TrimPrefix(data, "queue:force:")
		id, _ := strconv.ParseInt(idStr, 10, 64)
		_, _ = bb.b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
			CallbackQueryID: cb.ID,
			Text:            "⚡ Interrupting current task and running instruction now...",
		})

		msgID := 0
		if cb.Message.Message != nil {
			msgID = cb.Message.Message.ID
		}
		_, _ = bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
			ChatID:    cbChatID,
			MessageID: msgID,
			Text:      "⚡ <b>Interrupted running task. Executing this instruction now!</b>",
			ParseMode: models.ParseModeHTML,
		})

		_ = bb.db.PrioritizeMessage(id)
		if bb.runner != nil {
			_ = bb.runner.Interrupt()
		}
		return
	}

	// Handle cancel queued item
	if strings.HasPrefix(data, "queue:cancel:") {
		idStr := strings.TrimPrefix(data, "queue:cancel:")
		id, _ := strconv.ParseInt(idStr, 10, 64)
		_, _ = bb.b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
			CallbackQueryID: cb.ID,
			Text:            "Cancelled instruction.",
		})

		msgID := 0
		if cb.Message.Message != nil {
			msgID = cb.Message.Message.ID
		}
		_, _ = bb.b.EditMessageText(ctx, &bot.EditMessageTextParams{
			ChatID:    cbChatID,
			MessageID: msgID,
			Text:      "❌ <i>Instruction cancelled.</i>",
			ParseMode: models.ParseModeHTML,
		})

		_ = bb.db.CancelMessage(id)
		return
	}
}

func (bb *BridgeBot) downloadToInbox(ctx context.Context, projectPath, fileID, filename string) (*media.SavedFile, error) {
	fileObj, err := bb.b.GetFile(ctx, &bot.GetFileParams{FileID: fileID})
	if err != nil {
		return nil, fmt.Errorf("could not get file details: %w", err)
	}

	downloadURL := bb.b.FileDownloadLink(fileObj)
	resp, err := http.Get(downloadURL)
	if err != nil {
		return nil, fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	maxBytes := int64(bb.cfg.Limits.MaxFileSizeMB) * 1024 * 1024
	if maxBytes <= 0 {
		maxBytes = 20 * 1024 * 1024
	}

	saved, err := media.SaveInboxFile(projectPath, filename, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("error saving file to inbox: %w", err)
	}

	if saved.Size > maxBytes {
		_ = os.Remove(saved.Path)
		return nil, fmt.Errorf("file exceeds the %d MB download limit", bb.cfg.Limits.MaxFileSizeMB)
	}

	return saved, nil
}

func (bb *BridgeBot) downloadAndQueueMedia(ctx context.Context, chatID, senderID int64, batchKey, promptPrefix, fileID, filename, caption string, isVoice bool) {
	if chatID == 0 {
		chatID = bb.cfg.Telegram.AllowedUserID
	}
	pCfg := bb.cfg.Projects[bb.curProject]
	saved, err := bb.downloadToInbox(ctx, pCfg.Path, fileID, filename)
	if err != nil {
		_, _ = bb.b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID: chatID,
			Text:   fmt.Sprintf("❌ %v", err),
		})
		return
	}

	saved.IsVoice = isVoice

	bb.batcher.AddForBatch(batchKey, media.BatchMeta{
		ChatID:       chatID,
		SenderID:     senderID,
		PromptPrefix: promptPrefix,
		Caption:      caption,
	}, *saved)
}

type ExtractedImage struct {
	Caption string
	Path    string
}

var (
	imgRegex      = regexp.MustCompile(`!\[([^\]]*)\]\((?:file:\/\/)?([^)]+\.(?:png|jpg|jpeg|webp|gif|bmp))\)`)
	carouselRegex = regexp.MustCompile("(?s)````carousel\\s*\\n.*?\\n\\s*````|```carousel\\s*\\n.*?\\n\\s*```")
	slideRegex    = regexp.MustCompile(`(?m)^\s*<!--\s*slide\s*-->\s*$\n?`)
)

func extractImages(text, baseDir string) ([]ExtractedImage, string) {
	var images []ExtractedImage
	seenPaths := make(map[string]bool)

	matches := imgRegex.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		caption := strings.TrimSpace(m[1])
		rawPath := strings.TrimSpace(m[2])

		// Strip file:// prefix if present
		rawPath = strings.TrimPrefix(rawPath, "file://")

		var resolved string
		if filepath.IsAbs(rawPath) {
			resolved = rawPath
		} else if baseDir != "" {
			resolved = filepath.Join(baseDir, rawPath)
		} else {
			resolved = rawPath
		}

		if _, err := os.Stat(resolved); err == nil && !seenPaths[resolved] {
			seenPaths[resolved] = true
			images = append(images, ExtractedImage{
				Caption: caption,
				Path:    resolved,
			})
		}
	}

	cleaned := text
	if len(images) > 0 {
		cleaned = carouselRegex.ReplaceAllString(cleaned, "")
		cleaned = slideRegex.ReplaceAllString(cleaned, "")
		cleaned = strings.TrimSpace(cleaned)
	}

	return images, cleaned
}

func (bb *BridgeBot) dispatchImages(ctx context.Context, targetChat int64, images []ExtractedImage) {
	if len(images) == 0 {
		return
	}
	if targetChat == 0 {
		targetChat = bb.cfg.Telegram.AllowedUserID
	}

	if len(images) == 1 {
		img := images[0]
		f, err := os.Open(img.Path)
		if err != nil {
			log.Printf("[BridgeBot] Failed to open image %s: %v", img.Path, err)
			return
		}
		defer f.Close()

		_, err = bb.b.SendPhoto(ctx, &bot.SendPhotoParams{
			ChatID:  targetChat,
			Photo:   &models.InputFileUpload{Filename: filepath.Base(img.Path), Data: f},
			Caption: img.Caption,
		})
		if err != nil {
			log.Printf("[BridgeBot] SendPhoto failed: %v", err)
		}
		return
	}

	// Multiple images: send in groups of up to 10
	for i := 0; i < len(images); i += 10 {
		end := i + 10
		if end > len(images) {
			end = len(images)
		}
		batch := images[i:end]

		if len(batch) == 1 {
			img := batch[0]
			f, err := os.Open(img.Path)
			if err != nil {
				continue
			}
			_, _ = bb.b.SendPhoto(ctx, &bot.SendPhotoParams{
				ChatID:  targetChat,
				Photo:   &models.InputFileUpload{Filename: filepath.Base(img.Path), Data: f},
				Caption: img.Caption,
			})
			_ = f.Close()
			continue
		}

		mediaList := make([]models.InputMedia, 0, len(batch))
		var openFiles []*os.File

		for idx, img := range batch {
			f, err := os.Open(img.Path)
			if err != nil {
				continue
			}
			openFiles = append(openFiles, f)
			attachName := fmt.Sprintf("attach://img_%d%s", idx, filepath.Ext(img.Path))
			mediaList = append(mediaList, &models.InputMediaPhoto{
				Media:           attachName,
				Caption:         img.Caption,
				MediaAttachment: f,
			})
		}

		if len(mediaList) > 0 {
			_, err := bb.b.SendMediaGroup(ctx, &bot.SendMediaGroupParams{
				ChatID: targetChat,
				Media:  mediaList,
			})
			if err != nil {
				log.Printf("[BridgeBot] SendMediaGroup batch failed: %v", err)
			}
		}

		for _, f := range openFiles {
			_ = f.Close()
		}
	}
}
