package notify_test

import (
	"regexp"
	"strings"
	"testing"

	"koro/internal/notify"
)

// reFormal finds the formal address ("siz", "hesabınız", "yapabilirsiniz").
var reFormal = regexp.MustCompile(`(?i)(^|[^\p{L}])(siz|sizi|size|sizin|sizinle|\p{L}+[iıuü]n[iıuü]z\p{L}*|\p{L}+s[iıuü]n[iıuü]z)([^\p{L}]|$)`)

var reTag = regexp.MustCompile(`<[^>]*>`)

// Turkish messages address the reader as "sen", like the web (BE-294). The
// formal "siz" stays only where the message is itself an official document.
var formalTemplates = map[string]string{
	"kvkk/dsr_completed":     "the answer to a KVKK request",
	"billing/invoice_issued": "the e-mail that carries an invoice to a company's mailbox",
}

func TestTemplates_TurkishAddressesTheReaderInformally(t *testing.T) {
	t.Parallel()
	for p, f := range baseTemplates(t) {
		id, _, ok := strings.Cut(p, ".tr.")
		if !ok || formalTemplates[id] != "" || strings.HasPrefix(id, "messaging/club_inquiry") { // BE-292 owns these
			continue
		}
		if m := reFormal.FindString(reTag.ReplaceAllString(string(f.Data), " ")); m != "" {
			t.Errorf("%s: %q is the formal address; write \"sen\" (or list the template in formalTemplates)", p, strings.TrimSpace(m))
		}
	}
}

// Codes of the data model are shown by their Turkish names; a code the
// template does not know is shown as it is.
func TestTemplates_TurkishShowsNamesNotCodes(t *testing.T) {
	t.Parallel()
	tpl := loadTemplates(t, baseTemplates(t))
	item := func(typ, status string) map[string]any {
		return map[string]any{"dsr_id": "d1", "type": typ, "status": status, "due_date": "2027-01-01", "days_left": 3}
	}
	for _, tt := range []struct {
		id   string
		data map[string]any
		want []string
	}{
		{"identity.role_alert", map[string]any{"kind": "role_granted", "role": "finance_admin"}, []string{"Finans yöneticisi"}},
		{"identity.role_alert", map[string]any{"kind": "role_granted", "role": "new_role"}, []string{"new_role"}},
		{"catalog.commerce_policy_changed", map[string]any{"scope": "seller_org", "commission_payer": "buyer"},
			[]string{"Satıcı kuruluş", "alıcı öder"}},
		{"kvkk.dsr_submitted", map[string]any{"type": "access", "channel": "in_person"}, []string{"Verilere erişim", "Elden"}},
		{"kvkk.dsr_deadlines", map[string]any{"items": []map[string]any{item("erasure", "in_progress"), item("new_type", "received")}},
			[]string{"Silme (hesabın kapatılması)", "İşlemde", "new_type", "Alındı"}},
		{"identity.verify_email", map[string]any{"valid_minutes": "1440"}, []string{"24 saat geçerlidir"}},
		{"identity.verify_email", map[string]any{"valid_minutes": "90"}, []string{"90 dakika geçerlidir"}},
	} {
		tt.data["name"] = "Ada"
		r, err := tpl.Render(tt.id, "tr", notify.RenderInput{Data: tt.data})
		if err != nil {
			t.Errorf("Render(%s) error = %v", tt.id, err)
			continue
		}
		for _, body := range []string{r.Text, r.HTML} {
			for _, w := range tt.want {
				if !strings.Contains(body, w) {
					t.Errorf("%s: no %q in\n%s", tt.id, w, body)
				}
			}
		}
	}
}
