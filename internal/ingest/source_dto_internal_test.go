package ingest

import (
	"encoding/json"
	"strings"
	"testing"
	"uuid"
)

// TestSourceDTO_ClubNameAndRefusedMatch (BE-273): both fields are optional: a
// source without them is answered as before.
func TestSourceDTO_ClubNameAndRefusedMatch(t *testing.T) {
	t.Parallel()
	club := uuid.NewV7()
	for name, tc := range map[string]struct {
		src  Source
		club string
		want []string
		not  []string
	}{
		"a withdrawn match": {Source{ClubOrgID: &club, ClubMatchRefused: true}, "Örnek Kulüp",
			[]string{`"club_name":"Örnek Kulüp"`, `"club_match_refused":true`, `"club_verified":false`}, nil},
		"a source of no club": {Source{}, "", nil, []string{"club_name", "club_match_refused"}},
	} {
		b, err := json.Marshal(toSourceDTO(tc.src, tc.club))
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range tc.want {
			if !strings.Contains(string(b), w) {
				t.Errorf("%s: no %s in %s", name, w, b)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(string(b), w) {
				t.Errorf("%s: %s in %s", name, w, b)
			}
		}
	}
}
