package ingest

import "koro/internal/platform/problem"

// Errors of the ingest module (05 §4.2).
var (
	// ErrNotFound: no such imported event, source or imported club (or not
	// visible: a hidden event on the public surface).
	ErrNotFound = problem.New(problem.NotFound, "ingest.not_found", "Not found")
	// ErrSourceCancelled is only for the public detail of a previously
	// published event, with no event data attached.
	ErrSourceCancelled = problem.New(problem.NotFound, "ingest.source_cancelled", "Event cancelled at source")
	// ErrSourceExists: another source has this URL.
	ErrSourceExists = problem.New(problem.Conflict, "ingest.source_exists", "A source with this URL exists")
	// ErrURLNotAllowed: the URL is not a public http(s) address the
	// fetcher may read (scheme, port, credentials, private or local host).
	ErrURLNotAllowed = problem.New(problem.Invalid, "ingest.url_not_allowed", "URL is not allowed")
	// ErrAdapterMismatch: the adapter does not yield the source's kind, or
	// a club source names a club of another university.
	ErrAdapterMismatch = problem.New(problem.Invalid, "ingest.adapter_mismatch",
		"Adapter, kind and scope do not fit together")
	// ErrNotFetchable: an adapter that never fetches (instagram_graph,
	// manual_paste) cannot be enabled or run.
	ErrNotFetchable = problem.New(problem.Invalid, "ingest.not_fetchable", "This adapter does not fetch pages")
	// ErrInvalidState: the imported event is not in a state that allows
	// the change (already promoted, rejected, hidden …).
	ErrInvalidState = problem.New(problem.Conflict, "ingest.invalid_state", "Imported event state does not allow this")
	// ErrUnknownPilot: no built-in sources for this pilot key.
	ErrUnknownPilot = problem.New(problem.Invalid, "ingest.unknown_pilot", "Unknown pilot university")
	// ErrQuickImportImagesOff: the quick import was given posters while
	// reading posters is off in this environment (INGEST_QUICK_IMPORT_IMAGES;
	// prod until the lawyer's review): paste the post text instead.
	ErrQuickImportImagesOff = problem.New(problem.Invalid, "ingest.quick_import_images_off",
		"Reading posters is turned off; paste the post text")
	// ErrAccountOptedOut: the social account's owner asked that it not be
	// read (BE-221, ingest_social_optouts): it is not added or enabled and
	// none of its events is made public (BE-253).
	ErrAccountOptedOut = problem.New(problem.Invalid, "ingest.account_opted_out",
		"This account's owner asked that it not be read")

	// The clubs' Instagram connections (BE-226).

	// ErrInstagramOff: this environment has no Instagram app (or no key to seal
	// a token with): nothing can be connected here.
	ErrInstagramOff = problem.New(problem.Unavailable, "ingest.instagram_off", "Connecting Instagram is not available here")
	// ErrInstagramState: the state was not given to this session for this club,
	// was used, or is older than ten minutes: start again.
	ErrInstagramState = problem.New(problem.Invalid, "ingest.instagram_state_invalid",
		"This attempt to connect Instagram is no longer valid; start again")
	// ErrInstagramCode: Instagram does not know the code (used, expired).
	ErrInstagramCode = problem.New(problem.Invalid, "ingest.instagram_code_refused",
		"Instagram did not confirm the connection; start again")
	// ErrInstagramScope: the owner did not allow the account's posts to be read.
	ErrInstagramScope = problem.New(problem.Invalid, "ingest.instagram_permission_missing",
		"The permission to read the account's posts was not given")
	// ErrInstagramTaken: the account is another club's connection now.
	ErrInstagramTaken = problem.New(problem.Conflict, "ingest.instagram_connected_elsewhere",
		"This Instagram account is connected to another club")
	// ErrInstagramOtherAccount: the club is connected to another account: that
	// one is disconnected first (a browser signed in to the wrong account must
	// not replace the club's).
	ErrInstagramOtherAccount = problem.New(problem.Conflict, "ingest.instagram_other_account",
		"The club is connected to another Instagram account; disconnect it first")
	// ErrInstagramNotConnected: a connected source cannot be enabled without its
	// connection: the club connects the account again.
	ErrInstagramNotConnected = problem.New(problem.Conflict, "ingest.instagram_not_connected",
		"The club's Instagram connection has ended; the club must connect it again")
	// ErrInstagramSignature: a callback that Meta did not sign.
	ErrInstagramSignature = problem.New(problem.Unauthenticated, "ingest.instagram_signature_invalid",
		"The request is not signed by Meta")
	// ErrAccountConnected: the account is read through its club's connection,
	// not from its public page.
	ErrAccountConnected = problem.New(problem.Conflict, "ingest.account_connected",
		"The club connected this account; it is read through the connection")
	// ErrAccountWithdrawn: the account's owner connected it once and then had its
	// data deleted: its public page is read again only after a new consent.
	ErrAccountWithdrawn = problem.New(problem.Conflict, "ingest.account_withdrawn",
		"This account's owner had its data deleted; it is read again only when the club connects it")
)

// errUnavailable: a late-bound dependency is missing (503).
var errUnavailable = problem.ErrUnavailable
