package pipeline

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// cleanCreate validates createPipelineItem (422 naming the member): one
// target, a known stage, a lost reason only with lost, the next step's and
// the note's text.
func cleanCreate(in CreateInput) (CreateInput, error) {
	switch {
	case (in.EventID == nil) == (in.HostOrgID == nil):
		return in, problem.Field("body", "give exactly one of event_id and host_org_id")
	case in.AssigneeNone && in.AssigneeID != nil:
		return in, problem.Field("body.assignee_user_id", "must be a member's ID or empty")
	}
	if in.Stage == "" {
		in.Stage = StageInterested
	}
	if !in.Stage.Valid() {
		return in, problem.Field("body.stage", "must be interested, contacted, negotiating, won or lost")
	}
	if in.LostReason != nil {
		if !in.LostReason.Valid() {
			return in, problem.Field("body.lost_reason", "is not a lost reason")
		}
		if in.Stage != StageLost {
			return in, ErrLostReasonStage.WithFields(problem.FieldError{Location: "body.lost_reason", Message: "only with the lost stage"})
		}
	}
	if in.NextStep != nil {
		step, err := cleanNextStep(*in.NextStep)
		if err != nil {
			return in, err
		}
		in.NextStep = &step
	}
	if in.Note != nil {
		body, err := cleanBody("body.note", *in.Note)
		if err != nil {
			return in, err
		}
		in.Note = &body
	}
	return in, nil
}

// cleanPatch validates updatePipelineItem.
func cleanPatch(p Patch) (Patch, error) {
	if p.Stage != nil && !p.Stage.Valid() {
		return p, problem.Field("body.stage", "must be interested, contacted, negotiating, won or lost")
	}
	if p.LostReason != nil && !p.LostReason.Valid() {
		return p, problem.Field("body.lost_reason", "is not a lost reason")
	}
	if p.NextStep != nil {
		step, err := cleanNextStep(*p.NextStep)
		if err != nil {
			return p, err
		}
		p.NextStep = &step
	}
	return p, nil
}

// cleanNote validates addPipelineNote: a known kind, the text, a day that
// is not in the future (the day a contact happened).
func (s *service) cleanNote(in NoteInput) (NoteInput, error) {
	if !in.Kind.Valid() {
		return in, problem.Field("body.kind", "must be note, call, email or meeting")
	}
	body, err := cleanBody("body.body", in.Body)
	if err != nil {
		return in, err
	}
	in.Body = body
	if in.OccurredOn != nil && in.OccurredOn.After(s.today()) {
		return in, problem.Field("body.occurred_on", "must not be in the future")
	}
	return in, nil
}

// cleanNextStep normalises a next step: one line (NFC, spaces folded, no
// control or bidi characters), 1 to MaxNextStep characters.
func cleanNextStep(s string) (string, error) {
	n, err := textx.NormalizeText(s)
	if err != nil {
		return "", problem.Field("body.next_step", "contains control or bidi characters")
	}
	if c := utf8.RuneCountInString(n); c < 1 || c > MaxNextStep {
		return "", problem.Field("body.next_step", "must be 1 to "+strconv.Itoa(MaxNextStep)+" characters")
	}
	return n, nil
}

// cleanBody normalises a note's text: line breaks and tabs stay, other
// control and bidi characters are refused; NFC, trimmed, 1 to MaxNote
// characters (pipeline_notes_body_chk).
func cleanBody(field, s string) (string, error) {
	if !utf8.ValidString(s) {
		return "", problem.Field(field, "must be UTF-8")
	}
	for _, r := range s {
		if (unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r') || bidi(r) {
			return "", problem.Field(field, "contains control or bidi characters")
		}
	}
	n := norm.NFC.String(strings.TrimSpace(strings.ReplaceAll(s, "\r", "")))
	if c := utf8.RuneCountInString(n); c < 1 || c > MaxNote {
		return "", problem.Field(field, "must be 1 to "+strconv.Itoa(MaxNote)+" characters")
	}
	return n, nil
}

// bidi reports the Unicode bidirectional control characters (Trojan
// Source; the same set textx refuses in one-line text).
func bidi(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C
}
