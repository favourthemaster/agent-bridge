package telegram

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-bridge/internal/config"
	"agent-bridge/internal/db"
	"agent-bridge/internal/runner"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

func TestAuthMiddleware(t *testing.T) {
	allowedID := int64(123456789)
	middleware := AuthMiddleware(allowedID)

	var nextCalled bool
	handler := middleware(func(ctx context.Context, b *bot.Bot, update *models.Update) {
		nextCalled = true
	})

	// 1. Authorized user message
	nextCalled = false
	updateAuthorized := &models.Update{
		Message: &models.Message{
			From: &models.User{ID: allowedID},
		},
	}
	handler(context.Background(), nil, updateAuthorized)
	if !nextCalled {
		t.Errorf("expected authorized update to proceed to next handler")
	}

	// 2. Unauthorized user message
	nextCalled = false
	updateUnauthorized := &models.Update{
		Message: &models.Message{
			From: &models.User{ID: 999999999},
		},
	}
	handler(context.Background(), nil, updateUnauthorized)
	if nextCalled {
		t.Errorf("expected unauthorized update to be silently dropped")
	}

	// 3. Authorized callback query
	nextCalled = false
	updateCallback := &models.Update{
		CallbackQuery: &models.CallbackQuery{
			From: models.User{ID: allowedID},
		},
	}
	handler(context.Background(), nil, updateCallback)
	if !nextCalled {
		t.Errorf("expected authorized callback to proceed")
	}
}

func TestCommandHandler(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cmd_test.db")

	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("failed opening db: %v", err)
	}
	defer database.Close()

	cfg := &config.Config{
		Telegram: config.TelegramConfig{AllowedUserID: 12345},
		Projects: map[string]config.ProjectConfig{
			"coachly": {Path: tempDir, DefaultModel: "gemini-3.8-flash-high"},
		},
		Models: []config.ModelConfig{
			{ID: "gemini-3.8-flash-high", DisplayName: "Gemini 3.8 Flash"},
			{ID: "claude-sonnet-4-6", DisplayName: "Claude Sonnet 4.6"},
		},
		Defaults: config.DefaultsConfig{Project: "coachly", Verbosity: "normal"},
	}

	fake := runner.NewFakeRunner()
	sess, _ := database.GetOrCreateSession("coachly", "gemini-3.8-flash-high", "normal")

	// Notice: b is nil in this test because we test command routing & state changes
	ch := NewCommandHandler(nil, cfg, database, fake, 12345, sess, "coachly")

	// Test verbosity change
	ch.HandleCommand(context.Background(), "/quiet")
	if sess.Verbosity != "quiet" {
		t.Errorf("expected verbosity to be 'quiet', got %s", sess.Verbosity)
	}

	// Verify persistence in DB
	sessReloaded, _ := database.GetOrCreateSession("coachly", "gemini-3.8-flash-high", "normal")
	if sessReloaded.Verbosity != "quiet" {
		t.Errorf("expected persisted verbosity 'quiet', got %s", sessReloaded.Verbosity)
	}
}

func TestActionTickerLifecycle(t *testing.T) {
	ticker := &ActionTicker{chatID: 12345}
	// Verify Start and Stop do not panic or deadlock
	ticker.mu.Lock()
	ticker.running = true
	ticker.stopCh = make(chan struct{})
	ticker.mu.Unlock()

	ticker.Stop()
	if ticker.running {
		t.Errorf("expected ticker.running to be false after Stop()")
	}
}

func TestExtractImages(t *testing.T) {
	tempDir := t.TempDir()
	img1Path := filepath.Join(tempDir, "screen1.png")
	img2Path := filepath.Join(tempDir, "screen2.png")

	if err := os.WriteFile(img1Path, []byte("fake png 1"), 0644); err != nil {
		t.Fatalf("failed creating test image 1: %v", err)
	}
	if err := os.WriteFile(img2Path, []byte("fake png 2"), 0644); err != nil {
		t.Fatalf("failed creating test image 2: %v", err)
	}

	rawText := "Here is the verification result:\n\n" +
		"````carousel\n" +
		"![Original App Launch](file://" + img1Path + ")\n" +
		"<!-- slide -->\n" +
		"![Hot Reload with (Live Test)](" + img2Path + ")\n" +
		"````\n\n" +
		"### What We Tested\n" +
		"All verification checks passed."

	images, cleaned := extractImages(rawText, tempDir)

	if len(images) != 2 {
		t.Fatalf("expected 2 extracted images, got %d", len(images))
	}

	if images[0].Caption != "Original App Launch" || images[0].Path != img1Path {
		t.Errorf("unexpected image 0: %+v", images[0])
	}
	if images[1].Caption != "Hot Reload with (Live Test)" || images[1].Path != img2Path {
		t.Errorf("unexpected image 1: %+v", images[1])
	}

	if strings.Contains(cleaned, "carousel") {
		t.Errorf("expected cleaned text not to contain 'carousel', got:\n%s", cleaned)
	}
	if strings.Contains(cleaned, "<!-- slide -->") {
		t.Errorf("expected cleaned text not to contain slide comment, got:\n%s", cleaned)
	}
	if !strings.Contains(cleaned, "Here is the verification result:") {
		t.Errorf("expected preamble text preserved, got:\n%s", cleaned)
	}
	if !strings.Contains(cleaned, "### What We Tested") {
		t.Errorf("expected trailing markdown preserved, got:\n%s", cleaned)
	}
}


func TestDynamicAuthMiddlewareGroupsAndUsers(t *testing.T) {
	tempDir := t.TempDir()
	database, err := db.Open(filepath.Join(tempDir, "auth_test.db"))
	if err != nil {
		t.Fatalf("failed opening db: %v", err)
	}
	defer database.Close()

	ownerID := int64(7534561147)
	_, _ = database.AddAllowedUser("@teammate", ownerID)
	_ = database.AddAllowedGroup(-100555, "Team Group", ownerID)

	mw := DynamicAuthMiddleware(ownerID, database)
	var called bool
	handler := mw(func(ctx context.Context, b *bot.Bot, update *models.Update) {
		called = true
	})

	// 1. Owner can run /group add inside an unallowed group to bootstrap it
	called = false
	handler(context.Background(), nil, &models.Update{
		Message: &models.Message{
			From: &models.User{ID: ownerID, Username: "owner"},
			Chat: models.Chat{ID: -100999, Type: models.ChatTypeSupergroup, Title: "New Group"},
			Text: "/group add",
		},
	})
	if !called {
		t.Errorf("expected owner /group add bootstrap command to pass middleware")
	}

	// 2. Allowed username in unallowed group is dropped
	called = false
	handler(context.Background(), nil, &models.Update{
		Message: &models.Message{
			From: &models.User{ID: 444, Username: "teammate"},
			Chat: models.Chat{ID: -100999, Type: models.ChatTypeGroup, Title: "Unallowed"},
			Text: "hello",
		},
	})
	if called {
		t.Errorf("expected message in unallowed group to be dropped")
	}

	// 3. Allowed username in allowed group passes
	called = false
	handler(context.Background(), nil, &models.Update{
		Message: &models.Message{
			From: &models.User{ID: 444, Username: "Teammate"},
			Chat: models.Chat{ID: -100555, Type: models.ChatTypeSupergroup, Title: "Team Group"},
			Text: "hello",
		},
	})
	if !called {
		t.Errorf("expected allowed username in allowed group to pass")
	}

	// 4. Unknown user in allowed group is dropped
	called = false
	handler(context.Background(), nil, &models.Update{
		Message: &models.Message{
			From: &models.User{ID: 888, Username: "stranger"},
			Chat: models.Chat{ID: -100555, Type: models.ChatTypeSupergroup, Title: "Team Group"},
			Text: "hello",
		},
	})
	if called {
		t.Errorf("expected unknown user in allowed group to be dropped")
	}

	// 5. Allowed username in private DM passes
	called = false
	handler(context.Background(), nil, &models.Update{
		Message: &models.Message{
			From: &models.User{ID: 444, Username: "teammate"},
			Chat: models.Chat{ID: 444, Type: models.ChatTypePrivate},
			Text: "hi in dm",
		},
	})
	if !called {
		t.Errorf("expected allowed username in DM to pass")
	}
}

func TestCommandHandlerAllowlistAndSendTo(t *testing.T) {
	tempDir := t.TempDir()
	database, err := db.Open(filepath.Join(tempDir, "cmd_allow_test.db"))
	if err != nil {
		t.Fatalf("failed opening db: %v", err)
	}
	defer database.Close()

	ownerID := int64(1001)
	cfg := &config.Config{
		Telegram: config.TelegramConfig{AllowedUserID: ownerID},
		Projects: map[string]config.ProjectConfig{
			"ws": {Path: tempDir, DefaultModel: "gemini-4-hydrogen-high"},
		},
		Models: []config.ModelConfig{{ID: "gemini-4-hydrogen-high", DisplayName: "Gemini 4"}},
	}
	sess, _ := database.GetOrCreateSession("ws", "gemini-4-hydrogen-high", "normal")
	ch := NewCommandHandler(nil, cfg, database, runner.NewFakeRunner(), ownerID, sess, "ws")
	ch.SetBotUsername("favour_agent_bot")

	var sent []*bot.SendMessageParams
	ch.sendFn = func(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
		sent = append(sent, params)
		return &models.Message{ID: len(sent)}, nil
	}

	// Owner adds user & current group via @bot command
	if !ch.HandleCommandWithContext(context.Background(), CommandContext{ChatID: ownerID, ChatType: models.ChatTypePrivate, SenderID: ownerID}, "/user add @alice") {
		t.Fatalf("expected /user add handled")
	}
	if ok, _ := database.IsAllowedUser("alice", 0); !ok {
		t.Errorf("expected alice to be added")
	}

	groupID := int64(-100777)
	if !ch.HandleCommandWithContext(context.Background(), CommandContext{ChatID: groupID, ChatType: models.ChatTypeSupergroup, ChatTitle: "Dev Group", SenderID: ownerID}, "/group@favour_agent_bot add") {
		t.Fatalf("expected /group@favour_agent_bot add handled")
	}
	if ok, _ := database.IsAllowedGroup(groupID); !ok {
		t.Errorf("expected group %d to be added", groupID)
	}
	if sent[len(sent)-1].ChatID != groupID {
		t.Errorf("expected group command reply to go to group %d, got %v", groupID, sent[len(sent)-1].ChatID)
	}

	// Non-owner cannot add/remove users
	sentBefore := len(sent)
	ch.HandleCommandWithContext(context.Background(), CommandContext{ChatID: groupID, ChatType: models.ChatTypeSupergroup, SenderID: 2002}, "/user add @evil")
	if ok, _ := database.IsAllowedUser("evil", 0); ok {
		t.Errorf("non-owner must not be able to add allowed users")
	}
	if len(sent) == sentBefore || !strings.Contains(sent[len(sent)-1].Text, "Owner only") {
		t.Errorf("expected owner-only rejection message")
	}

	// Owner can /sendto allowed group by ID or title
	ch.HandleCommandWithContext(context.Background(), CommandContext{ChatID: ownerID, ChatType: models.ChatTypePrivate, SenderID: ownerID}, "/sendto -100777 Hello team!")
	foundTarget := false
	for _, m := range sent {
		if m.ChatID == groupID && m.Text == "Hello team!" {
			foundTarget = true
		}
	}
	if !foundTarget {
		t.Errorf("expected /sendto to dispatch 'Hello team!' to group %d", groupID)
	}

	// Command targeted at a different bot is ignored
	if ch.HandleCommandWithContext(context.Background(), CommandContext{ChatID: groupID, ChatType: models.ChatTypeSupergroup, SenderID: ownerID}, "/status@other_bot") {
		t.Errorf("expected command addressed to @other_bot to be ignored")
	}
}

func TestReplyContextAndMentionStripping(t *testing.T) {
	if got := stripLeadingBotMention("@favour_agent_bot hello world", "favour_agent_bot"); got != "hello world" {
		t.Errorf("unexpected stripped mention: %q", got)
	}
	if got := stripLeadingBotMention("@FAVOUR_AGENT_BOT: check this", "favour_agent_bot"); got != "check this" {
		t.Errorf("unexpected stripped mention with colon: %q", got)
	}
	if !isCommandForOtherBot("/status@other_bot", "favour_agent_bot") {
		t.Errorf("expected /status@other_bot to be flagged as for another bot")
	}
	if isCommandForOtherBot("/status@favour_agent_bot", "favour_agent_bot") {
		t.Errorf("expected /status@favour_agent_bot not to be flagged as for another bot")
	}

	bb := &BridgeBot{}
	msg := &models.Message{
		Chat: models.Chat{ID: -100123, Type: models.ChatTypeSupergroup, Title: "Eng Chat"},
		From: &models.User{ID: 10, FirstName: "Favour", Username: "favour"},
		ReplyToMessage: &models.Message{
			ID:   42,
			From: &models.User{ID: 99, FirstName: "Alex", Username: "alex_dev"},
			Text: "Build failed on linux/amd64 because of missing env var",
		},
		Quote: &models.TextQuote{Text: "missing env var"},
		Text:  "@favour_agent_bot explain this",
	}

	prefix := bb.buildMessagePrefix(context.Background(), msg, "")
	if !strings.Contains(prefix, `Group: "Eng Chat"`) || !strings.Contains(prefix, "@favour") {
		t.Errorf("expected group and sender attribution in prefix, got:\n%s", prefix)
	}
	if !strings.Contains(prefix, "@alex_dev") || !strings.Contains(prefix, "Quoted excerpt: missing env var") || !strings.Contains(prefix, "Build failed on linux/amd64") {
		t.Errorf("expected tagged message + quote context in prefix, got:\n%s", prefix)
	}
}
