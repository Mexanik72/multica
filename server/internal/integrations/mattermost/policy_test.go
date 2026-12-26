package mattermost

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type policyFixture struct {
	config string
	err    error
	drops  chan string
}

func (f *policyFixture) RecordMattermostIssueThread(context.Context, db.RecordMattermostIssueThreadParams) error {
	return errors.New("unexpected issue link")
}

func (f *policyFixture) GetChannelInstallation(_ context.Context, p db.GetChannelInstallationParams) (db.ChannelInstallation, error) {
	return db.ChannelInstallation{ID: p.ID, Status: "active", Config: []byte(f.config)}, f.err
}
func (f *policyFixture) RecordChannelInboundDrop(_ context.Context, p db.RecordChannelInboundDropParams) error {
	if f.drops != nil {
		f.drops <- p.DropReason
	}
	return nil
}
func fixturePolicy(id string, threads, posts bool) *policyFixture {
	return &policyFixture{config: fmt.Sprintf(`{"app_id":%q,"direct_messages":true,"channel_policy":[{"channel_id":%q,"dialog":"linked","allow_thread_replies":%t,"allow_channel_posts":%t}]}`, testAppID, id, threads, posts)}
}
func testSender(rest *restClient, id string) *sender {
	return newSender(rest, deliveryPolicy{store: fixturePolicy(id, true, true), appID: testAppID})
}

func TestDialogsDefaultOffEvenWithSendRights(t *testing.T) {
	for _, cfg := range []string{
		`{"app_id":"a"}`,
		`{"app_id":"a","channel_policy":[]}`,
		`{"app_id":"a","channel_policy":[{"channel_id":"c","allow_thread_replies":true,"allow_channel_posts":true}]}`,
		`{"app_id":"a","channel_policy":[{"channel_id":"c","allow_thread_replies":true,"dialog":"other"}]}`,
	} {
		for _, kind := range []channel.ChatType{channel.ChatTypeP2P, channel.ChatTypeGroup} {
			if allowsConversation([]byte(cfg), kind, "c") {
				t.Fatalf("enabled by default: %s", cfg)
			}
		}
	}
}

func TestDiscussionOnlyForAddressedHumanChannelText(t *testing.T) {
	owner := uuid.NewString()
	config := []byte(fmt.Sprintf(`{"app_id":"a","channel_policy":[{"channel_id":"c","allow_thread_replies":true,"dialog":"everyone","discussion_owner":%q}]}`, owner))
	inst := engine.ResolvedInstallation{Platform: db.ChannelInstallation{Config: config}}
	for _, tc := range []struct {
		text, kind, id  string
		rootByBot, want bool
	}{
		{"@helper status?", "O", "c", false, true},
		{"status?", "P", "c", true, true},
		{"status?", "P", "c", false, false},
		{"@helper status?", "D", "c", false, false},
		{"@helper status?", "O", "other", false, false},
		{"@helper /new test", "O", "c", false, false},
		{"@helper /clear", "O", "c", false, false},
		{"@helper /issue title", "O", "c", false, false},
	} {
		msg, ok := inboundFromPosted(Post{ID: "p", ChannelID: tc.id, UserID: "human", Message: tc.text}, postedData{ChannelType: tc.kind}, inboundParams{appID: "a", botUsername: "helper", rootAuthoredByBot: tc.rootByBot})
		if !ok || discussionFor(inst, msg).Valid != tc.want {
			t.Errorf("%+v: discussion eligibility mismatch", tc)
		}
	}
}

func TestDiscussionTriggerRequiresAnApprover(t *testing.T) {
	grant := ChannelPermission{ChannelID: "c", AllowThreadReplies: true, Dialog: DialogEveryone}
	config := []byte(`{"app_id":"a","channel_policy":[{"channel_id":"c","allow_thread_replies":true,"dialog":"everyone"}]}`)
	if allowsConversation(config, channel.ChatTypeGroup, "c") {
		t.Fatal("enabled a discussion without an approver")
	}
	save := func(actor string) {
		t.Helper()
		policy, err := EncodePolicy(config, []ChannelPermission{grant}, actor)
		if err != nil {
			t.Fatal(err)
		}
		config = []byte(fmt.Sprintf(`{"app_id":"a","channel_policy":%s}`, policy))
	}
	owner := uuid.New()
	save(owner.String())
	grant.AllowChannelPosts = true
	save(uuid.NewString())
	if !allowsConversation(config, channel.ChatTypeGroup, "c") || DiscussionOwner(config, "c").Bytes != owner {
		t.Fatal("changing send rights moved the trigger to another user")
	}
	grant.Dialog = DialogLinked
	save(uuid.NewString())
	if DiscussionOwner(config, "c").Valid || !allowsConversation(config, channel.ChatTypeGroup, "c") {
		t.Fatal("switching to linked-only must revoke the trigger but keep linked conversations")
	}
}

func TestChannelPermissions(t *testing.T) {
	for _, threads := range []bool{false, true} {
		for _, posts := range []bool{false, true} {
			t.Run(fmt.Sprintf("thread=%t/posts=%t", threads, posts), func(t *testing.T) {
				rec := newPostRecorder(t)
				store := fixturePolicy("chan1", threads, posts)
				s := newSender(newRESTClient(rec.server.URL, "tok", nil), deliveryPolicy{store: store, appID: testAppID})
				for _, tc := range []struct {
					root    string
					allowed bool
				}{{"", posts}, {"root", threads}} {
					_, err := s.Send(t.Context(), channel.OutboundMessage{ChatID: "chan1", ThreadID: tc.root, Text: "send"})
					if (err == nil) != tc.allowed {
						t.Errorf("explicit root %q: %v", tc.root, err)
					}
				}
				for _, root := range []string{"", "root"} {
					msg := groupInbound("question")
					msg.Source.ThreadID = root
					before := len(rec.posts)
					_, err := s.reply(t.Context(), msg, "answer")
					allowed := threads || (posts && root == "")
					if (err == nil) != allowed || (!allowed && len(rec.posts) != before) {
						t.Fatalf("reply to %q: %v (%v)", root, err, rec.posts)
					}
					if allowed {
						want := ""
						if threads {
							want = replyRoot(root, msg.MessageID)
						}
						if got := rec.posts[before].RootID; got != want {
							t.Errorf("got root %q want %q", got, want)
						}
					}
				}
			})
		}
	}
}

func TestPolicyRecheckedAndLongPostPreflight(t *testing.T) {
	rec := newPostRecorder(t)
	store := fixturePolicy("chan1", false, true)
	s := newSender(newRESTClient(rec.server.URL, "tok", nil), deliveryPolicy{store: store, appID: testAppID})
	out := channel.OutboundMessage{ChatID: "chan1", Text: strings.Repeat("x", maxPostRunes+1)}
	if _, err := s.Send(t.Context(), out); err == nil || !strings.Contains(err.Error(), "thread") || len(rec.posts) != 0 {
		t.Fatalf("preflight: %v posts=%d", err, len(rec.posts))
	}
	out.Text = "one"
	if _, err := s.Send(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	store.config = fixturePolicy("chan1", false, false).config
	if _, err := s.Send(t.Context(), out); err == nil {
		t.Fatal("permission survived revocation")
	}
	store.config = fmt.Sprintf(`{"app_id":%q}`, testAppID)
	if _, err := s.Send(t.Context(), out); err == nil {
		t.Fatal("unconfigured allowed explicit send")
	}
	msg := groupInbound("question")
	if _, err := s.reply(t.Context(), msg, "legacy"); err == nil || len(rec.posts) != 1 {
		t.Fatal("legacy reply", err)
	}
	for _, cfg := range []string{fmt.Sprintf(`{"app_id":%q,"channel_policy":[]}`, testAppID), fmt.Sprintf(`{"app_id":%q,"channel_policy":null}`, testAppID), fixturePolicy("other", true, true).config, "{", `{"app_id":"replacement"}`} {
		store.config = cfg
		if _, err := s.reply(t.Context(), msg, "deny"); err == nil {
			t.Fatalf("allowed %s", cfg)
		}
	}
	store.config = fixturePolicy("chan1", true, true).config
	store.err = errors.New("read error")
	if _, err := s.reply(t.Context(), msg, "deny"); err == nil {
		t.Fatal("allowed on error")
	}
	store.err = nil
	msg.Source.ChatType = "unknown"
	if _, err := s.reply(t.Context(), msg, "deny"); err == nil {
		t.Fatal("unknown type")
	}
	if len(rec.posts) != 1 {
		t.Fatalf("got %d posts", len(rec.posts))
	}
}

func TestDeniedServicePosts(t *testing.T) {
	h := newReplierHarness(t)
	store := fixturePolicy("chan1", false, false)
	store.drops = make(chan string, 16)
	h.replier.policy = store
	msg := groupInbound("/issue example")
	for _, outcome := range []engine.Outcome{engine.OutcomeNeedsBinding, engine.OutcomeHelp, engine.OutcomeAgentOffline, engine.OutcomeAgentArchived, engine.OutcomeFreshPending, engine.OutcomeChatStarted, engine.OutcomeIssueUsage} {
		h.replier.Reply(t.Context(), h.inst, msg, engine.Result{Outcome: outcome})
	}
	rest := newRESTClient(DecodePublicConfig(h.inst.Platform.(db.ChannelInstallation).Config).ServerURL, "tok", nil)
	policy := deliveryPolicy{store: store, appID: testAppID}
	c := &mattermostChannel{rest: rest, policy: policy, logger: slog.Default()}
	c.notifyUnsupported(t.Context(), msg)
	media := &mediaResolver{policy: store, logger: slog.Default()}
	media.notifyUnavailable(t.Context(), rest, h.inst, msg)
	media.NotifyMediaAbandoned(t.Context(), h.inst, msg, engine.MediaAbandonment{})
	for _, duplicate := range []bool{false, true} {
		h.replier.Reply(t.Context(), h.inst, msg, engine.Result{Outcome: engine.OutcomeIngested, IssueID: pgtype.UUID{Valid: true}, IssueDuplicate: duplicate})
	}
	h.replier.Reply(t.Context(), h.inst, msg, engine.Result{Outcome: engine.OutcomeDropped, DropReason: engine.DropReasonNonWorkspaceMember})
	if _, err := c.Send(t.Context(), channel.OutboundMessage{ChatID: "chan1", Text: "explicit"}); !errors.Is(err, errPost) {
		t.Fatalf("channel.Send: %v", err)
	}
	if len(store.drops) != 13 {
		t.Fatalf("got %d service refusals", len(store.drops))
	}
	for len(store.drops) > 0 {
		<-store.drops
	}
	c.notifyIssueDispatchError(msg)
	select {
	case <-store.drops:
	case <-t.Context().Done():
		t.Fatal("missing issue refusal")
	}
	if len(h.sent()) != 0 {
		t.Fatal("a denied notice was posted")
	}
}

func TestPostFailureIsSafeAndNeverRetried(t *testing.T) {
	for _, status := range []int{307, 500, 200} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Location", "/next")
			w.WriteHeader(status)
			if status != 200 {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": r.Header.Get("Authorization")})
			}
		}))
		defer srv.Close()
		s := testSender(newRESTClient(srv.URL, "bot-secret", srv.Client()), "chan1")
		_, err := s.Send(t.Context(), channel.OutboundMessage{ChatID: "chan1", Text: "send"})
		if err == nil || strings.Contains(err.Error(), "bot-secret") || calls != 1 || (status == 200 && !strings.Contains(err.Error(), "may have been created")) {
			t.Errorf("status %d: calls %d, error %v", status, calls, err)
		}
	}
}

type outboundFixture struct {
	*policyFixture
	task     db.AgentTaskQueue
	delivery db.ChannelTaskDelivery
	recorded int
}

func (f *outboundFixture) GetAgentTask(context.Context, pgtype.UUID) (db.AgentTaskQueue, error) {
	return f.task, nil
}
func (f *outboundFixture) TaskHasChannelIngestedMessages(context.Context, pgtype.UUID) (bool, error) {
	return true, nil
}
func (f *outboundFixture) GetChannelTaskDelivery(context.Context, pgtype.UUID) (db.ChannelTaskDelivery, error) {
	return f.delivery, nil
}
func (f *outboundFixture) SetChatMessageChannelOutboundProvenanceByTask(context.Context, db.SetChatMessageChannelOutboundProvenanceByTaskParams) (int64, error) {
	return 1, nil
}
func (f *outboundFixture) RecordChannelOutboundMessage(context.Context, db.RecordChannelOutboundMessageParams) error {
	f.recorded++
	return nil
}

func TestDiscussionSilenceAndRevocation(t *testing.T) {
	h := newReplierHarness(t)
	cfg := h.inst.Platform.(db.ChannelInstallation).Config
	owner := uuid.New()
	app := DecodePublicConfig(cfg).AppID
	grant := fmt.Sprintf(`[{"channel_id":"dev","allow_thread_replies":true,"dialog":"everyone","discussion_owner":%q}]`, owner.String())
	f := &outboundFixture{policyFixture: &policyFixture{config: strings.TrimSuffix(string(cfg), "}") + `,"channel_policy":` + grant + "}"}, delivery: db.ChannelTaskDelivery{
		ChannelType: "mattermost", ChatType: string(channel.ChatTypeGroup), ChannelChatID: "dev:root", ChannelThreadID: nullText("root"), ChannelMessageID: nullText("p1"),
		Config: []byte(fmt.Sprintf(`{"channel_id":"dev","trigger_owner":%q,"app_id":%q}`, owner.String(), app))}}
	f.task.OriginatorUserID = pgtype.UUID{Bytes: owner, Valid: true}
	out := NewOutbound(f, nil, nil, nil)
	send := func(text string) error {
		return out.processEvent(t.Context(), events.Event{ChatSessionID: uuid.NewString(), TaskID: uuid.NewString(), Payload: protocol.ChatDonePayload{Content: text}})
	}
	if err := send("  [[MULTICA_SILENT]]\n"); err != nil || len(h.sent()) != 0 || f.recorded != 0 {
		t.Fatal("silence published", err)
	}
	if err := send("reply"); err != nil || len(h.sent()) != 1 || h.sent()[0].RootID != "root" {
		t.Fatal("missing reply in original thread", err)
	}
	f.config = strings.Replace(f.config, `"dialog":"everyone"`, `"dialog":"off"`, 1)
	if err := send("late"); !errors.Is(err, errThread) || len(h.sent()) != 1 {
		t.Fatal("replied after revocation", err)
	}
}

func TestChatDoneEnforcesPolicyOnOriginalMention(t *testing.T) {
	h := newReplierHarness(t)
	cfg := h.inst.Platform.(db.ChannelInstallation).Config
	f := &outboundFixture{policyFixture: &policyFixture{drops: make(chan string, 2)}, delivery: db.ChannelTaskDelivery{
		ChannelType: string(TypeMattermost), ChatType: string(channel.ChatTypeGroup), ChannelChatID: "chan1:p1", Config: []byte(`{"channel_id":"chan1"}`), ChannelMessageID: nullText("p1"), ChannelThreadID: nullText("p1")}}
	out := NewOutbound(f, nil, nil, nil)
	e := events.Event{ChatSessionID: uuid.NewString(), TaskID: uuid.NewString(), Payload: protocol.ChatDonePayload{Content: "answer"}}
	setPolicy := func(policy string) {
		f.config = strings.TrimSuffix(string(cfg), "}") + `,"channel_policy":` + policy + "}"
	}
	setPolicy(`[{"channel_id":"chan1","allow_channel_posts":true,"dialog":"linked"}]`)
	if err := out.processEvent(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	if posts := h.sent(); len(posts) != 1 || posts[0].RootID != "" || posts[0].ChannelID != "chan1" {
		t.Fatalf("expected top level: %+v", posts)
	}
	f.delivery.ChannelMessageID = nullText("p2")
	if err := out.processEvent(t.Context(), e); !errors.Is(err, errThread) || len(f.drops) != 1 || <-f.drops != "threads" {
		t.Fatalf("nested mention: %v", err)
	}
	f.config = string(cfg)
	if err := out.processEvent(t.Context(), e); err == nil {
		t.Fatal("legacy delivery should be muted")
	}
	setPolicy("[]")
	f.delivery.ChatType = string(channel.ChatTypeP2P)
	f.delivery.ChannelThreadID = pgtype.Text{}
	f.delivery.ChannelChatID = "dm"
	f.delivery.Config = nil
	if err := out.processEvent(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	if posts := h.sent(); len(posts) != 2 || f.recorded != 2 || posts[1].ChannelID != "dm" {
		t.Fatalf("legacy and DM delivery: %+v ledger=%d", posts, f.recorded)
	}
}

func TestToolLogsOnlyDeliveryMetadata(t *testing.T) {
	const id = "abcdefghijklmnopqrstuvwxy1"
	secret := uuid.NewString()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/users/me/channels":
			fmt.Fprintf(w, `[{"id":%q,"type":"O","name":"support"}]`, id)
		case "/api/v4/posts":
			http.Error(w, secret, 500)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	box, err := secretbox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := box.Seal([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	store := fixturePolicy(id, true, true)
	inst := db.ChannelInstallation{ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, Config: []byte(strings.TrimSuffix(store.config, "}") + fmt.Sprintf(`,"server_url":%q,"access_token_encrypted":%q}`, srv.URL, base64.StdEncoding.EncodeToString(sealed)))}
	var logs bytes.Buffer
	service := &InstallService{box: box, logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	task := uuid.New()
	result, err := service.CallTool(t.Context(), store, inst, pgtype.UUID{Bytes: task, Valid: true}, "post_to_channel", map[string]string{"channel_id": id, "message": "private body"})
	if err == nil || !strings.Contains(err.Error(), "may have been created") || strings.Contains(logs.String()+result+err.Error(), secret) || strings.Contains(logs.String(), "private body") {
		t.Fatal("unsafe or missing delivery error")
	}
	if !strings.Contains(logs.String(), task.String()) || !strings.Contains(logs.String(), id) {
		t.Fatal("missing delivery attribution")
	}
}
