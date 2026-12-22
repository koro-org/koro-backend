package storage_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"koro/internal/platform/httpclient/httpclienttest"
	"koro/internal/platform/storage"
)

// TestS3_RedirectsCarryNoCredentialAndNoObject (BE-303) pins the SDK's own
// redirect rule, which S3 needs (a 307 sends a request to the bucket's
// region) and which is therefore left on: 302 is not followed, an upload is
// not sent on, and a request that follows a 307 to another host arrives
// without the signature. The secret key is never sent at all.
func TestS3_RedirectsCarryNoCredentialAndNoObject(t *testing.T) {
	t.Parallel()
	head := func(t *testing.T, s *storage.S3) error {
		_, err := s.Stat(t.Context(), "files", "cv/x")
		return err
	}
	put := func(t *testing.T, s *storage.S3) error {
		return s.PutObject(t.Context(), storage.PutInput{Bucket: "files", Key: "cv/x", Body: bytes.NewReader([]byte("object")),
			Size: 6, ContentType: "application/pdf", ContentDisposition: "attachment"})
	}
	for _, tc := range []struct {
		name    string
		status  int
		do      func(*testing.T, *storage.S3) error
		follows bool
	}{
		{"head 302", http.StatusFound, head, false},
		{"head 307", http.StatusTemporaryRedirect, head, true},
		{"put 302", http.StatusFound, put, false},
		{"put 307", http.StatusTemporaryRedirect, put, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := httpclienttest.NewRedirector(t, tc.status)
			err := tc.do(t, newS3(t, r.URL))
			if !tc.follows {
				if err == nil {
					t.Error("a redirect counted as a success")
				}
				r.WantNotFollowed(t)
				return
			}
			got := r.Reached()
			if len(got) != 1 {
				t.Fatalf("requests on the other host = %q, want one", got)
			}
			for _, secret := range []string{"Authorization", "test-access", "test-secret-key"} {
				if strings.Contains(got[0], secret) {
					t.Errorf("the other host got %s: %s", secret, got[0])
				}
			}
		})
	}
}
