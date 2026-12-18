package feed_test

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/feed"
	"koro/internal/files"
	"koro/internal/outreach"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// uuidRe matches the IDs of a trace.
var uuidRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// trace is everything a creation leaves behind as JSON: the post and its
// images, the events, the audit records, the units of company_a. Each ID
// is replaced by the order it first appears in, so two runs compare.
func (e *env) trace(t *testing.T, v feed.PostView) string {
	t.Helper()
	type event struct {
		Topic, Aggregate string
		ID               uuid.UUID
		Actor            *uuid.UUID
		Payload          json.RawMessage
	}
	var evs []event
	for _, x := range e.out.Events() {
		evs = append(evs, event{x.Topic, x.AggregateType, x.AggregateID, x.ActorUserID, x.Payload})
	}
	stored, err := e.mem.GetPost(t.Context(), v.Post.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != v.Post.Status {
		t.Fatalf("answered status %s, stored %s", v.Post.Status, stored.Status)
	}
	b, err := json.MarshalIndent(map[string]any{
		"post": stored, "manage": feed.ToManageDTO(v), "events": evs, "audit": e.audit.All(),
		"posts_left": e.remaining(t, "company_a"), "dispatches_left": e.dispatchUnits(t, "company_a"),
	}, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	return uuidRe.ReplaceAllStringFunc(string(b), func(id string) string {
		if seen[id] == "" {
			seen[id] = "id" + strconv.Itoa(len(seen)+1)
		}
		return seen[id]
	})
}

// TestCreateAndPublish_SameAsTwoSteps (BE-243): publish: true leaves the
// same post, events, audit records and units as createPost or
// createTargetedPost followed by publishPost: a trusted organization's
// post is published, a new one's waits for review.
func TestCreateAndPublish_SameAsTwoSteps(t *testing.T) {
	t.Parallel()
	post := func(actor, org string, in func(e *env) feed.PostInput) func(*testing.T, *env, bool) feed.PostView {
		return func(t *testing.T, e *env, publish bool) feed.PostView {
			t.Helper()
			pi := in(e)
			pi.Publish = publish
			return e.create(t, actor, org, pi)
		}
	}
	targeted := func(t *testing.T, e *env, publish bool) feed.PostView {
		t.Helper()
		in := withDispatch(uniTargeted("Staj"), outreach.ChannelPush)
		in.Post.Publish = publish
		v, err := e.svc.CreateTargetedPost(t.Context(), persona(t, "company_member"), orgID("company_a"), in)
		if err != nil {
			t.Fatal(err)
		}
		if v.DispatchID == nil || v.Remaining == nil || *v.Remaining != 1 {
			t.Fatalf("dispatch %v, remaining %v", v.DispatchID, v.Remaining)
		}
		return v.PostView
	}
	text := func(*env) feed.PostInput { return textInput("Staj ilanı") }
	for name, tc := range map[string]struct {
		actor   string
		trusted string // org made trusted first
		create  func(t *testing.T, e *env, publish bool) feed.PostView
		want    feed.Status
		topic   string
	}{
		"new company waits for review": {"company_member", "", post("company_member", "company_a", text),
			feed.StatusPendingReview, domainevent.TopicPostSubmittedForReview},
		"trusted company": {"company_admin", "company_a", post("company_admin", "company_a", text),
			feed.StatusPublished, domainevent.TopicPostPublished},
		"club image for followers": {"club_admin", "club_a", post("club_admin", "club_a", func(e *env) feed.PostInput {
			return feed.PostInput{Kind: feed.KindImage, AudienceKind: feed.AudienceFollowers,
				Media: []feed.MediaInput{{FileID: e.files.upload(orgID("club_a"), files.ScanClean), AltText: "Afiş"}}}
		}), feed.StatusPublished, domainevent.TopicPostPublished},
		"targeted with a dispatch": {"company_member", "company_a", targeted, feed.StatusPublished,
			domainevent.TopicPostPublished},
		"targeted of a new company": {"company_member", "", targeted, feed.StatusPendingReview,
			domainevent.TopicPostSubmittedForReview},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run := func(atOnce bool) string {
				e := newEnv(t)
				if tc.trusted != "" {
					e.trust(tc.trusted)
				}
				e.audience.add(30, uniKey)
				e.grantPosts(t, "company_a", 2)
				e.grantDispatches(t, "company_a", 2)
				v := tc.create(t, e, atOnce)
				if !atOnce {
					if v.Post.Status != feed.StatusDraft {
						t.Fatalf("without publish the post is %s", v.Post.Status)
					}
					var err error
					if v, err = e.svc.PublishPost(t.Context(), persona(t, tc.actor), v.Post.ID); err != nil {
						t.Fatal(err)
					}
				}
				if v.Post.Status != tc.want || !slices.Contains(e.out.Topics(), tc.topic) ||
					len(e.audit.Of(authz.FeedPostPublish)) != 1 {
					t.Fatalf("status %s, topics %v", v.Post.Status, e.out.Topics())
				}
				return e.trace(t, v)
			}
			if one, two := run(true), run(false); one != two {
				t.Fatalf("at once:\n%s\n\nin two steps:\n%s", one, two)
			}
		})
	}
}

// TestCreateAndPublish_NeedsBothRights (BE-243): for every persona and
// organization kind, publish: true succeeds exactly when creating and then
// publishing does, and whoever is refused leaves no draft behind.
func TestCreateAndPublish_NeedsBothRights(t *testing.T) {
	t.Parallel()
	for _, p := range authztest.Personas() {
		for _, org := range []string{"club_a", "company_a", "uni_a"} {
			t.Run(p.Name+"/"+org, func(t *testing.T) {
				t.Parallel()
				two := newEnv(t)
				v, want := two.svc.CreatePost(t.Context(), p.Actor, orgID(org), textInput("Duyuru"))
				if want == nil {
					_, want = two.svc.PublishPost(t.Context(), p.Actor, v.Post.ID)
				}
				e := newEnv(t)
				in := textInput("Duyuru")
				in.Publish = true
				_, err := e.svc.CreatePost(t.Context(), p.Actor, orgID(org), in)
				if problemStatus(err) != problemStatus(want) {
					t.Fatalf("at once = %v, in two steps = %v", err, want)
				}
				rows, rerr := e.mem.PostsOfAuthor(t.Context(), p.Actor.UserID)
				if rerr != nil || (len(rows) == 1) != (err == nil) {
					t.Fatalf("posts = %d, %v after %v", len(rows), rerr, err)
				}
				if err != nil && (len(e.audit.All()) != 0 || len(e.out.Events()) != 0) {
					t.Fatalf("a refusal left %v, %v", e.audit.Actions(), e.out.Topics())
				}
			})
		}
	}
}

// problemStatus is the HTTP status of err (0: none).
func problemStatus(err error) int {
	if p, ok := errors.AsType[*problem.Error](err); ok {
		return p.Status()
	}
	if err != nil {
		return -1
	}
	return 0
}

// TestCreateAndPublish_Refusals (BE-243): what refuses a publication
// refuses the request with publishPost's error. (That nothing stays of it
// is the transaction's: TestTargetedPost_ConsumeAndPostSameTx_RollbackReleases.)
func TestCreateAndPublish_Refusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.trust("club_a")
	in := feed.PostInput{Kind: feed.KindImage, Publish: true,
		Media: []feed.MediaInput{{FileID: e.files.upload(orgID("club_a"), files.ScanPending), AltText: "Afiş"}}}
	_, err := e.svc.CreatePost(t.Context(), persona(t, "club_admin"), orgID("club_a"), in)
	problemtest.WantErr(t, err, files.ErrNotClean)
	if slices.Contains(e.out.Topics(), domainevent.TopicPostPublished) {
		t.Fatal("an unscanned image was published")
	}

	e.audience.add(30, uniKey)
	ti := uniTargeted("Staj")
	ti.Post.Publish = true
	_, err = e.svc.CreateTargetedPost(t.Context(), persona(t, "company_member"), orgID("company_a"), ti)
	problemtest.WantProblem(t, err, 403, "entitlements.not_entitled")

	e.mem.PutSettings(feed.OrgSettings{OrgID: orgID("club_a"), TrustLevel: feed.TrustSuspended})
	text := textInput("Duyuru")
	text.Publish = true
	_, err = e.svc.CreatePost(t.Context(), persona(t, "club_admin"), orgID("club_a"), text)
	problemtest.WantErr(t, err, feed.ErrPostingSuspended)
}

// TestCreateAndPublish_IdempotencyReplay (BE-243): a repeated request
// returns the published post and publishes once; the key of a draft is not
// the key of a published post.
func TestCreateAndPublish_IdempotencyReplay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.trust("company_a")
	cm := persona(t, "company_member")
	ctx := idempotency.WithKey(t.Context(), idempotency.Key{
		Scope: cm.UserID.String() + ":POST /api/v1/orgs/{org_id}/posts", Value: "publish-now-1", Status: 201})
	in := textInput("Duyuru")
	in.Publish = true
	first, err := e.svc.CreatePost(ctx, cm, orgID("company_a"), in)
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.svc.CreatePost(ctx, cm, orgID("company_a"), in)
	if err != nil || again.Post.ID != first.Post.ID || again.Post.Status != feed.StatusPublished {
		t.Fatalf("replay = %s %s, %v", again.Post.ID, again.Post.Status, err)
	}
	n := 0
	for _, topic := range e.out.Topics() {
		if topic == domainevent.TopicPostPublished {
			n++
		}
	}
	if n != 1 || len(e.audit.Of(authz.FeedPostPublish)) != 1 {
		t.Fatalf("published %d times", n)
	}
	in.Publish = false
	_, err = e.svc.CreatePost(ctx, cm, orgID("company_a"), in)
	problemtest.WantErr(t, err, idempotency.ErrKeyReused)
}
