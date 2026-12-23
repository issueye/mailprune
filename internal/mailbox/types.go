package mailbox

import "github.com/learningdog1/mailprune/internal/store"

// View types the UI renders, re-exported from the store so the UI
// depends only on this service layer (AGENTS.md: UI 只调 mailbox，
// 不直接碰 store). They are aliases, not copies: the service
// returns store rows and the UI reads the same values.
type (
	Account         = store.Account
	Folder          = store.Folder
	Message         = store.Message
	Attachment      = store.Attachment
	Draft           = store.Draft
	DraftAttachment = store.DraftAttachment
	OutboxItem      = store.OutboxItem
	OutboxState     = store.OutboxState
	PendingOp       = store.PendingOp
	OpState         = store.OpState
	SearchQuery     = store.SearchQuery
	DraftTombstone  = store.DraftTombstone
)

// Outbox states, re-exported for the UI's labels.
const (
	OutboxQueued    = store.OutboxQueued
	OutboxSending   = store.OutboxSending
	OutboxFailed    = store.OutboxFailed
	OutboxUncertain = store.OutboxUncertain
	OutboxSent      = store.OutboxSent
)

// Pending-op states, re-exported for the UI's labels.
const (
	OpPending  = store.OpPending
	OpConflict = store.OpConflict
)
