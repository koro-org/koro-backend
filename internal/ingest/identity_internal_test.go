package ingest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"
)

// TestOffTitle: a mark that stands apart says that the event is off; the same
// word in a title does not.
func TestOffTitle(t *testing.T) {
	t.Parallel()
	for title, want := range map[string]string{
		"İPTAL: Robotik Atölyesi":           "Robotik Atölyesi",
		"iptal edildi - Robotik Atölyesi":   "Robotik Atölyesi",
		"[ERTELENDİ] Robotik Atölyesi":      "Robotik Atölyesi",
		"**İPTAL** Robotik Atölyesi":        "Robotik Atölyesi",
		"Robotik Atölyesi (İptal edildi)":   "Robotik Atölyesi",
		"Robotik Atölyesi – IPTAL":          "Robotik Atölyesi",
		"CANCELLED: Robotics Workshop":      "Robotics Workshop",
		"Robotics Workshop [postponed]":     "Robotics Workshop",
		"İptal Kültürü Üzerine":             "",
		"Ertelendi mi? Zaman Yönetimi":      "",
		"Sanatta İptal":                     "",
		"İptal":                             "",
		"Cancelled Culture: A Conversation": "",
		"Robotik Atölyesi (kayıtlar açık)":  "",
	} {
		got, off := offTitle(title)
		if off != (want != "") || off && got != want {
			t.Errorf("offTitle(%q) = %q %v, want %q", title, got, off, want)
		}
	}
}

// TestSpeaksOfChange: a text that says an event is off or has changed, not one
// that says a place can be cancelled or a time may change.
func TestSpeaksOfChange(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"Etkinliğimiz iptal edilmiştir.":                         true,
		"Söyleşimizi iptal etmek zorunda kaldık":                 true,
		"Atölyemiz ileri bir tarihe ertelendi":                   true,
		"Etkinlik saati 19:00 olarak güncellendi":                true,
		"Yeni tarih: 21 Kasım":                                   true,
		"Yeni yerimiz: B-201":                                    true,
		"Salon değişikliği: B-201":                               true,
		"Duyuru\nİPTAL: Atölye 14 Kasım":                         true,
		"The event is cancelled":                                 true,
		"Kaydınızı son güne kadar iptal edebilirsiniz":           false,
		"Saatler değişebilir, hesabımızı takip edin":             false,
		"Yer değişmedi.":                                         false,
		"Yeni yerler keşfetmeye gidiyoruz":                       false,
		"Ayrıntılar ileri bir tarihte açıklanacak":               false,
		"Yapay Zekâ Atölyesi 14 Kasım 2026 18:00'de":             false,
		"İptal kültürünü konuşuyoruz, 14 Kasım 2026 Cumartesi":   false,
		"Registrations can be cancelled by e-mail until the day": false,
	} {
		if got := speaksOfChange(text); got != want {
			t.Errorf("speaksOfChange(%q) = %v", text, got)
		}
	}
}

// TestRecordIDs: each reader names its events by the surest identity the
// source gives, the same for the same event whatever its date; an identifier
// two events share names neither.
func TestRecordIDs(t *testing.T) {
	t.Parallel()
	parent := uuid.NewV7()
	ids := func(p Parsed) []string {
		out := make([]string, len(p.Events))
		for i, c := range p.Events {
			out[i] = c.Record
		}
		return out
	}
	gone := func(p Parsed) []string {
		var out []string
		for id := range p.Gone {
			out = append(out, id)
		}
		slices.Sort(out)
		return out
	}
	html := func(body string) Page {
		return Page{URL: "https://k.example.org/etkinlikler", At: feedNow, Body: []byte(body)}
	}
	ld := func(objects string) Page {
		return html(`<html><body><script type="application/ld+json">[` + objects + `]</script></body></html>`)
	}
	const tz = "DTSTART;TZID=Europe/Istanbul:"
	for name, tc := range map[string]struct {
		read       func() (Parsed, error)
		want, gone []string
	}{
		"calendar": {func() (Parsed, error) {
			return icalEvents(icalPage(
				"UID:a\nSUMMARY:Tek\n"+tz+"20261112T180000",
				"UID:s\nSUMMARY:Seri\n"+tz+"20261113T180000\nRRULE:FREQ=WEEKLY;COUNT=2",
				"UID:s\nSUMMARY:Seri\n"+tz+"20261121T180000\nRECURRENCE-ID;TZID=Europe/Istanbul:20261120T180000",
				"SUMMARY:Adsız\n"+tz+"20261122T180000",
				"UID:two\nSUMMARY:Bir\n"+tz+"20261123T180000", "UID:two\nSUMMARY:İki\n"+tz+"20261124T180000",
				"UID:off\nSUMMARY:İptal\n"+tz+"20261125T180000\nSTATUS:CANCELLED",
				"UID:far\nSUMMARY:Uzak\n"+tz+"20271125T180000")), nil
		}, []string{"uid:a", "uid:s|2026-11-13", "uid:s|2026-11-20", "day:2026-11-22|adsiz", "day:2026-11-23|bir", "day:2026-11-24|iki"},
			[]string{"uid:far", "uid:off"}},
		"json-ld": {func() (Parsed, error) {
			return htmlPageAdapter{}.Parse(context.Background(), Source{}, ld(
				`{"@type":"Event","name":"Bir","startDate":"2026-11-20","url":"/e/1"},`+
					`{"@type":"Event","name":"İki","startDate":"2026-11-21","url":"https://k.example.org/etkinlikler"},`+
					`{"@type":"Event","name":"Üç","startDate":"2026-11-22","url":"/e/3"},{"@type":"Event","name":"Dört","startDate":"2026-11-23","url":"/e/3"},`+
					`{"@type":"Event","url":"/e/5","eventStatus":"EventCancelled"},`+
					`{"@type":"Event","name":"Altı","startDate":"2026-11-24","eventStatus":"EventPostponed"}`))
		}, []string{"url:https://k.example.org/e/1", "day:2026-11-21|iki", "day:2026-11-22|uc", "day:2026-11-23|dort"},
			[]string{"day:2026-11-24|alti", "url:https://k.example.org/e/5"}},
		"an event's own page": {func() (Parsed, error) {
			return htmlPageAdapter{}.Parse(context.Background(), Source{URL: "https://k.example.org/e/7", ParentID: &parent},
				ld(`{"@type":"Event","name":"Yedi","startDate":"2026-11-20"}`))
		}, []string{"url:https://k.example.org/e/7"}, nil},
		"an event's own page, cancelled": {func() (Parsed, error) {
			return htmlPageAdapter{}.Parse(context.Background(), Source{URL: "https://k.example.org/e/7", ParentID: &parent},
				ld(`{"@type":"Event","name":"Yedi","startDate":"2026-11-20","eventStatus":"EventCancelled"}`))
		}, []string{}, []string{"url:https://k.example.org/e/7"}},
		"json list": {func() (Parsed, error) {
			return jsonAPIAdapter{}.Parse(context.Background(), Source{}, html(`{"EtkinlikList1":[{"EtkinlikId":7,"EtkinlikAdı":"Seminer",`+
				`"EtkinlikBaslangicTarihi":"2026-11-20T14:00:00"},{"EtkinlikId":8,"EtkinlikAdı":"İPTAL: Panel","EtkinlikBaslangicTarihi":"2026-11-21T14:00:00"}]}`))
		}, []string{"id:7"}, []string{"id:8"}},
	} {
		p, err := tc.read()
		if err != nil {
			t.Fatal(err)
		}
		if got := ids(p); !slices.Equal(got, tc.want) {
			t.Errorf("%s: records %q, want %q", name, got, tc.want)
		}
		if got := gone(p); !slices.Equal(got, tc.gone) {
			t.Errorf("%s: gone %q, want %q", name, got, tc.gone)
		}
	}
	if recordID(recordUID, strings.Repeat("a", maxRecordID+1)) != "" {
		t.Error("an endless identifier was kept")
	}
}

// TestModelRecords: an event the language model read is named by its
// document's own page only when that page holds no other.
func TestModelRecords(t *testing.T) {
	t.Parallel()
	const feed, one, two = "https://k.example.org/feed", "https://k.example.org/1", "https://k.example.org/2"
	docs := []Document{{URL: one, Text: "bir"}, {URL: two, Text: "iki"}, {URL: feed, Text: "üç"}}
	cands := []Candidate{{Doc: 0, Title: "Bir", StartDate: "2026-11-20"}, {Doc: 1, Title: "İki", StartDate: "2026-11-20"},
		{Doc: 1, Title: "Üç", StartDate: "2026-11-21"}, {Doc: 2, Title: "Dört", StartDate: "2026-11-22"}, {Doc: 9, Title: "Yok"}}
	modelRecords(Source{URL: feed}, docs, cands)
	want := []string{"url:" + one, "day:2026-11-20|iki", "day:2026-11-21|uc", "day:2026-11-22|dort", "day:|yok"}
	for i, c := range cands {
		if c.Record != want[i] {
			t.Errorf("candidate %d = %q, want %q", i, c.Record, want[i])
		}
	}
}

// TestICal_SeriesSpans: a series is whole until the window's end, or until the
// last occurrence a run takes; not when its rule or an exception is unread.
func TestICal_SeriesSpans(t *testing.T) {
	t.Parallel()
	const weekly = "UID:s\nSUMMARY:Seri\nDTSTART;TZID=Europe/Istanbul:20261112T180000\nRRULE:FREQ=WEEKLY"
	end := newSeriesSpan(feedNow).to
	for name, tc := range map[string]struct {
		vevents []string
		until   time.Time
	}{
		"ends in the window":  {[]string{weekly + ";COUNT=3"}, end},
		"cut at the bound":    {[]string{weekly}, time.Date(2027, 1, 28, 15, 0, 0, 0, time.UTC)},
		"cancelled":           {[]string{weekly + "\nSTATUS:CANCELLED"}, end},
		"a rule not known":    {[]string{weekly + ";BYSETPOS=1"}, time.Time{}},
		"an unread exception": {[]string{weekly + "\nEXDATE:yarın"}, time.Time{}},
		"two of one UID":      {[]string{weekly, weekly}, time.Time{}},
	} {
		if got := icalEvents(icalPage(tc.vevents...)).Series["uid:s"].to; !got.Equal(tc.until) {
			t.Errorf("%s: whole until %v, want %v", name, got, tc.until)
		}
	}
}
