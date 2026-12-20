package events_test

import (
	"strings"
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/events"
)

// TestGetEvent_DoorAccess_ByRole (BE-281): getEvent tells a signed-in
// caller what it may do at the event's door from the door's own authz
// decisions, also after the event ended (listMyStaffEvents leaves ended
// events out): the scanner scans, the event's manager and the organiser's
// admin also close the attendance; an attendee, another org's admin,
// platform_admin outside the platform org and the anonymous caller get no
// door_access key at all. The write responses carry none either.
func TestGetEvent_DoorAccess_ByRole(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ev, _ := e.endedDoor(t)
	if ev.DoorAccess != "" || strings.Contains(eventJSON(t, ev), `"door_access"`) {
		t.Fatalf("write response door_access = %q", ev.DoorAccess)
	}
	cases := []struct {
		who     string
		actor   authz.Actor
		want    events.DoorAccess
		manager bool
	}{
		{"event_staff", persona(t, "event_staff"), events.DoorScanner, false},
		{"event_manager_a", persona(t, "event_manager_a"), events.DoorManager, false},
		{"club_admin", persona(t, "club_admin"), events.DoorManager, true},
		{"student (attendee)", persona(t, "student"), "", false},
		{"other_club_admin (attendee)", persona(t, "other_club_admin"), "", false},
		{"platform_admin", persona(t, "platform_admin"), "", true},
		{"anonymous", authz.Anonymous(), "", false},
	}
	for _, c := range cases {
		v, err := e.svc.GetEvent(t.Context(), c.actor, ev.Event.ID)
		if err != nil {
			t.Fatalf("%s: GetEvent: %v", c.who, err)
		}
		dto := events.ToEventDTO(v)
		if v.DoorAccess != c.want || dto.DoorAccess != string(c.want) || v.Manager != c.manager {
			t.Errorf("%s: door_access = %q (dto %q), manager %v; want %q, %v", c.who, v.DoorAccess, dto.DoorAccess, v.Manager, c.want, c.manager)
		}
		if c.want == "" && strings.Contains(eventJSON(t, v), `"door_access"`) {
			t.Errorf("%s: door_access key present", c.who)
		}
		if dto.AttendanceFinalizedAt != nil {
			t.Errorf("%s: attendance_finalized_at = %v while open", c.who, dto.AttendanceFinalizedAt)
		}
	}
}

// TestGetEvent_AttendanceFinalizedAt (BE-281): once the attendance is
// closed, its managers and door workers read when; attendees and the
// anonymous caller do not (the key is absent).
func TestGetEvent_AttendanceFinalizedAt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ev, _ := e.endedDoor(t)
	at := e.clk.Now().UTC().Truncate(time.Microsecond)
	if _, err := e.svc.FinalizeEventAttendance(t.Context(), persona(t, "event_manager_a"), ev.Event.ID); err != nil {
		t.Fatal(err)
	}
	for who, a := range map[string]authz.Actor{
		"event_staff": persona(t, "event_staff"), "event_manager_a": persona(t, "event_manager_a"),
		"club_admin": persona(t, "club_admin"), "platform_admin": persona(t, "platform_admin"),
	} {
		v, err := e.svc.GetEvent(t.Context(), a, ev.Event.ID)
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		if got := events.ToEventDTO(v).AttendanceFinalizedAt; got == nil || !got.Equal(at) {
			t.Errorf("%s: attendance_finalized_at = %v, want %v", who, got, at)
		}
	}
	for who, a := range map[string]authz.Actor{
		"student": persona(t, "student"), "club_member": persona(t, "club_member"), "anonymous": authz.Anonymous(),
	} {
		v, err := e.svc.GetEvent(t.Context(), a, ev.Event.ID)
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		if js := eventJSON(t, v); strings.Contains(js, `"attendance_finalized_at"`) || strings.Contains(js, `"door_access"`) {
			t.Errorf("%s sees the door fields: %s", who, js)
		}
	}
}
