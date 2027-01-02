package v0

import "time"

// PublisherHistory contains only listing changes and the publisher's requests.
type PublisherHistory struct {
	Events     []PublisherEvent `json:"events" nullable:"false"`
	NextBefore int64            `json:"nextBefore,omitempty"`
}

type PublisherEvent struct {
	At           time.Time            `json:"at"`
	Version      string               `json:"version"`
	Action       string               `json:"action"`
	Code         string               `json:"code"`
	Reason       string               `json:"reason"`
	NextStep     string               `json:"nextStep"`
	Status       string               `json:"status,omitempty"`
	Message      string               `json:"message,omitempty"`
	Affected     []string             `json:"affected,omitempty"`
	Removed      []string             `json:"removed,omitempty"`
	Added        []string             `json:"added,omitempty"`
	Revalidation *RevalidationPreview `json:"revalidation,omitempty"`
}

// RevalidationPreview never authorizes or performs a status change.
type RevalidationPreview struct {
	Preview   bool       `json:"preview"`
	State     string     `json:"state"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
}
