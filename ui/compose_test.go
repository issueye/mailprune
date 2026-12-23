package ui

import (
	"context"
	"testing"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/mailbox"
)

func composeFixture(t *testing.T) (*uiState, *fakeSenderSyncer, int64) {
	t.Helper()
	syncer := &fakeSenderSyncer{}
	a, err := app.New(app.Options{DataDir: t.TempDir(), Tester: fakeTester{},
		Syncer: syncer})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Close)
	account, err := a.Store.CreateAccount(mail.Settings{
		Email: "user@example.com", ProviderKind: "manual",
		IMAPHost: "imap.example.com", IMAPPort: 993, IMAPSecurity: mail.SecurityTLS,
		SMTPHost: "smtp.example.com", SMTPPort: 465, SMTPSecurity: mail.SecurityTLS,
		AuthKind: mail.AuthPassword,
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	state := newUIState(a)
	state.refresh()
	state.openCompose(mailbox.DraftInput{AccountID: account.ID})
	state.cTo = "alice@example.com"
	state.cSubject = "你好"
	state.cBody = "正文内容"
	return state, syncer, account.ID
}

// TestSendComposeDoubleClickQueuesOnce: the busy guard is taken on
// the first click, so a second click queues nothing.
func TestSendComposeDoubleClickQueuesOnce(t *testing.T) {
	state, syncer, _ := composeFixture(t)
	state.sendCompose()
	state.sendCompose()
	if len(syncer.sent) != 1 {
		t.Fatalf("sent = %v, want exactly one", syncer.sent)
	}
	if state.composeOpen {
		t.Fatal("compose still open after send")
	}
	// Autosave after the send must not resurrect a draft.
	state.maybeAutosave()
	state.saveDraft(false)
	if drafts, _ := state.app.Mailbox.Drafts(context.Background(), 0); len(drafts) != 0 {
		t.Fatalf("draft residual after send: %+v", drafts)
	}
}

// TestAutosaveWaitsForDraftID: a second save while one is in flight
// does not create a duplicate draft; it re-saves with the landed ID.
func TestAutosaveWaitsForDraftID(t *testing.T) {
	state, _, accountID := composeFixture(t)
	state.cSaving = true // an autosave round-trip is in flight
	state.saveDraft(false)
	if !state.cSaveAgain {
		t.Fatal("second save did not defer")
	}
	if drafts, _ := state.app.Mailbox.Drafts(context.Background(), accountID); len(drafts) != 0 {
		t.Fatalf("duplicate draft created while saving: %+v", drafts)
	}
	// The in-flight save completes (here: runs now), lands its ID and
	// triggers the deferred save against the same draft.
	state.cSaving = false
	state.saveDraft(false)
	drafts, _ := state.app.Mailbox.Drafts(context.Background(), accountID)
	if len(drafts) != 1 {
		t.Fatalf("drafts = %+v, want exactly one", drafts)
	}
	if state.cDraftID != drafts[0].ID {
		t.Fatalf("cDraftID = %d, want %d", state.cDraftID, drafts[0].ID)
	}
}

// TestSendWaitsForAutosave: clicking send mid-autosave defers the
// send until the draft ID lands, then sends once and leaves no
// residual draft.
func TestSendWaitsForAutosave(t *testing.T) {
	state, syncer, accountID := composeFixture(t)
	state.cSaving = true // autosave in flight, draft ID not yet known
	state.sendCompose()
	if !state.cSendAfterSave || len(syncer.sent) != 0 {
		t.Fatalf("send did not defer: sendAfterSave=%v sent=%v",
			state.cSendAfterSave, syncer.sent)
	}
	// A second click while deferred still queues nothing.
	state.sendCompose()
	// The autosave completes; its apply runs the deferred send. (The
	// real completion is the in-flight save's apply closure, which
	// already passed the cSending guard; clear it to simulate.)
	state.cSaving = false
	state.cSending = false
	state.saveDraft(false)
	if len(syncer.sent) != 1 {
		t.Fatalf("sent = %v, want exactly one", syncer.sent)
	}
	if state.composeOpen {
		t.Fatal("compose still open after deferred send")
	}
	if drafts, _ := state.app.Mailbox.Drafts(context.Background(), accountID); len(drafts) != 0 {
		t.Fatalf("draft residual after deferred send: %+v", drafts)
	}
}
