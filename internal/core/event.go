package core

import (
	"encoding/json"
	"slices"
	"time"
	"unicode/utf8"
)

type EventType string

const (
	EventTransition EventType = "transition"
	EventGate       EventType = "gate"
	EventLock       EventType = "lock"
	EventNote       EventType = "note"
)

func EventTypes() []EventType {
	return []EventType{EventTransition, EventGate, EventLock, EventNote}
}

func (t EventType) Valid() bool {
	return slices.Contains(EventTypes(), t)
}

type Event struct {
	ID           int64
	DeploymentID DeploymentID
	Target       Target
	Type         EventType
	From         State
	To           State
	Actor        string
	Message      string
	Data         json.RawMessage
	OccurredAt   time.Time
}

const MaxNoteText = 500

func Truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	return string(runes[:limit-1]) + "…"
}

type NoteStep string

const (
	NoteTakeover    NoteStep = "takeover"
	NoteArgoCD      NoteStep = "argocd"
	NoteInterrupted NoteStep = "interrupted"
	NotePinMerge    NoteStep = "pin_merge"
	NotePinStray    NoteStep = "pin_stray"
)
