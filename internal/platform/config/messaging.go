package config

// Messaging configures the messaging module (internal/messaging); only
// tickets of the messaging module edit this file and the
// "# --- messaging ---" block of .env.example (BE-001 R7).
type Messaging struct {
	// ClubInquiriesEnabled opens the inquiries of companies to clubs and
	// universities and their correspondence (BE-289). While false (the
	// default) every club inquiry operation is registered but answers 404
	// to every signed-in user before any authorisation, and no event,
	// notification or follow-up record link comes out of the feature;
	// getClubInquiryStatus answers {"enabled": false} so that the web shows
	// no entry point. The KVKK provider, the retention and the expiry of
	// what was written before do not depend on it. It stays false in
	// production until the privacy notice covers the correspondence.
	ClubInquiriesEnabled bool `env:"MESSAGING_CLUB_INQUIRIES_ENABLED" envDefault:"false"`
}
