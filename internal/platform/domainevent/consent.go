package domainevent

import "uuid"

// Topics of the consent module (01 §6.2). Owner: consent tickets.
const (
	TopicConsentRecorded           = "consent.recorded"
	TopicConsentSubmissionReleased = "consent.submission_released"
)

var _ = register(
	spec("consent", Outbox, ConsentRecorded{}),
	spec("consent", Outbox, ConsentSubmissionReleased{}),
)

// ConsentRecorded: a consent was given or withdrawn (İYS submission).
type ConsentRecorded struct {
	ConsentID uuid.UUID `json:"consent_id"`
	UserID    uuid.UUID `json:"user_id"`
	Purpose   string    `json:"purpose"`
	Action    string    `json:"action"`
}

// Topic implements Payload.
func (ConsentRecorded) Topic() string { return TopicConsentRecorded }

// ConsentSubmissionReleased: an İYS submission that waited for its
// recipient to verify the address was released (held → pending, BE-267);
// consent's worker delivers it like the submission of consent.recorded.
type ConsentSubmissionReleased struct {
	SubmissionID uuid.UUID `json:"submission_id"`
	ConsentID    uuid.UUID `json:"consent_id"`
}

// Topic implements Payload.
func (ConsentSubmissionReleased) Topic() string { return TopicConsentSubmissionReleased }
