package ingest

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"koro/internal/platform/textx"
)

// Personal data never leaves for the language model (research §3, KVKK
// md. 9: no transfer abroad of what is not sent). Before extraction the
// page text is masked:
//
//   - web addresses are cut to their host: a path, a query or a user part
//     may carry a person's user name (a form link, a profile; saha testi
//     B-15, BE-219), the host is enough to tell a form or a video call;
//   - e-mail addresses and Turkish phone numbers, by pattern (exact);
//     @handles, by pattern ([hesap]);
//   - person names, by a heuristic that favours over-masking: a name after
//     an academic or honorific title (Prof. Dr., Doç., Öğr. Gör., Sayın,
//     Mr. …), the value of a labelled line (Konuşmacı:, Akademik Danışman:,
//     İletişim:, Speaker: …), the capitalised words before "ile
//     söyleşi/sohbet/buluşma" (a talk with a person), and (BE-219, T-434)
//     a given name of the lists in mask_words.go with the capitalised words
//     after it (a surname; an ambiguous name such as "Deniz" only before a
//     known surname), the capitalised words after a role ("eğitmen",
//     "konuğumuz", "DJ", "Sensei"), before an honorific ("Bey", "Hoca") or
//     a cue ("anısına", "anma", "'nin öncülüğünde", "yönetiminde",
//     "tarafından"), and a person joined to a masked one by "ve"/"and"/"&".
//     A name before an institution's or a place's word in the same run of
//     capitalised words names that place ("Mehmet Akif Ersoy
//     Üniversitesi", "Örnek Kişi Konferans Salonu") and stays, and so do
//     Atatürk's names (publicFigures). A name written with none of these
//     cues and not in the lists (a foreign name alone) still passes; the
//     extractor is told never to put a person in an event, the schema has
//     no person field, a title that still carries a mask is cleaned
//     (cleanTitle), and a title that may name a person is held back from
//     the public lists (titleNamesPerson).
//
// The masks are fixed tokens, so an evidence quote taken from the masked
// text still matches it (verifyEvidence).
const (
	maskEmail  = "[e-posta]"
	maskPhone  = "[telefon]"
	maskPerson = "[kişi]"
	maskHandle = "[hesap]"
)

// masks are the mask tokens.
var masks = []string{maskEmail, maskPhone, maskPerson, maskHandle}

var (
	emailRe = regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)*\.[a-z]{2,}`)
	// phoneRe: +90 / 0 prefixed or bare ten-digit Turkish numbers with
	// space, dot or hyphen groups ("0 (212) 359 00 00", "+90 532 123 45 67").
	phoneRe = regexp.MustCompile(`(?:\+\s?90[\s.-]?|\b)(?:0[\s.-]?)?\(?[1-9]\d{2}\)?[\s.-]?\d{3}[\s.-]?\d{2}[\s.-]?\d{2}\b`)
	// schemeURLRe: an http(s) or www address: its user part, path, query
	// and fragment go, the scheme and the host stay.
	schemeURLRe = regexp.MustCompile(`(?i)\b(https?://|www\.)(?:[^\s/@<>"'\[\]]*@)?([a-z0-9.-]*[a-z0-9](?::\d+)?)[^\s<>"'\[\]]*`)
	// bareURLRe: a host name written without a scheme but with a path
	// ("forms.example.org/u/ornek.kisi"): the path goes.
	bareURLRe = regexp.MustCompile(`(?i)(^|[\s(<"'])((?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,24})[/?#][^\s<>"'\[\]]*`)
	// atHandleRe: an @handle (a social account), never an e-mail address
	// (masked before) nor "@18:00".
	atHandleRe = regexp.MustCompile(`(^|[^\p{L}\p{N}_.@/\]])@[\p{L}_][\p{L}\p{N}_.]{0,29}`)
	// titleNameRe: one or more titles, then one to three capitalised words.
	titleNameRe = regexp.MustCompile(`(?:(?:Prof|Doç|Doc|Dr|Öğr|Ogr|Arş|Ars|Gör|Gor|Üyesi|Üye|Üys|Av|Uzm|Sn|Mr|Mrs|Ms|Assoc|Asst|Assist)\.\s*)+` +
		`(?:Sayın\s+)?(?:\p{Lu}[\p{L}'’.-]*\s*){1,3}`)
	sayinRe = regexp.MustCompile(`\b(?:Sayın|Sevgili)\s+(?:\p{Lu}[\p{L}'’-]*\s*){1,3}`)
	// labelRe: a labelled line whose value names a person.
	labelRe = regexp.MustCompile(`(?im)^(\s*(?:akademik danışman|danışman|danisman|konuşmacı(?:lar)?|konusmaci(?:lar)?|konuk(?:lar)?|` +
		`moderatör|moderator|sorumlu|iletişim|İletişim|iletisim|başkan|Başkan|baskan|yönetim kurulu|kurucu|eğitmen|egitmen|` +
		`sunucu|speakers?|guests?|advisors?|contact|president|instructors?|trainers?|host)\s*[:：-])[^\n]*`)
	// talkWithRe: "Ada Lovelace ile Söyleşi".
	talkWithRe = regexp.MustCompile(`(?:\p{Lu}[\p{L}'’.-]*\s+){1,3}(ile|İle)(\s+)(söyleşi|Söyleşi|sohbet|Sohbet|buluşma|Buluşma|imza|İmza)`)
)

// maskPersonalData returns s with web addresses cut to their host and
// e-mail addresses, phone numbers, @handles and the person names the
// heuristic finds replaced by fixed masks.
func maskPersonalData(s string) string {
	s = cutURLs(s)
	s = emailRe.ReplaceAllString(s, maskEmail)
	s = phoneRe.ReplaceAllString(s, maskPhone)
	s = atHandleRe.ReplaceAllString(s, "${1}"+maskHandle)
	s = labelRe.ReplaceAllString(s, "${1} "+maskPerson)
	s = titleNameRe.ReplaceAllString(s, maskPerson+" ")
	s = sayinRe.ReplaceAllString(s, maskPerson+" ")
	s = talkWithRe.ReplaceAllString(s, maskPerson+" ${1}${2}${3}")
	return maskNames(s)
}

// cutURLs cuts every web address of s to its scheme and host (a closing
// parenthesis the address swallowed is given back).
func cutURLs(s string) string {
	s = schemeURLRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := schemeURLRe.FindStringSubmatch(m)
		out := sub[1] + sub[2]
		if strings.HasSuffix(m, ")") && !strings.Contains(m, "(") {
			out += ")"
		}
		return out
	})
	return bareURLRe.ReplaceAllString(s, "${1}${2}")
}

// ---- names

// nameKey folds a word for the lists of mask_words.go: Turkish lower case,
// the Turkish letters and circumflexes to ASCII ("İSMAİL", "Ismail" →
// "ismail").
func nameKey(s string) string { return keyFold.Replace(textx.LowerTR(s)) }

var keyFold = strings.NewReplacer("ı", "i", "ş", "s", "ğ", "g", "ç", "c", "ö", "o", "ü", "u", "â", "a", "î", "i",
	"û", "u")

// wordRe finds the words of a text: a mask, an initial ("A."), or letters
// with hyphens and an apostrophe suffix ("Örnek-Kişi'nin").
var wordRe = regexp.MustCompile(`\[kişi\]|\p{Lu}\.|\p{L}[\p{L}\p{M}]*(?:-\p{L}[\p{L}\p{M}]*)*(?:['’]\p{L}+)?`)

// word is one word of a text.
type word struct {
	start, end int    // byte span, the suffix included
	key        string // nameKey of the word without its apostrophe suffix
	suffix     bool   // an apostrophe suffix follows ("Örnek'in")
	tail       string // nameKey of that suffix ("in")
	capital    bool   // starts with an upper-case letter
	upper      bool   // two letters or more, all upper-case
	// acronym: upper, five letters at most, on a line not written in
	// capitals ("ODTÜ", "KİM", "IEEE"); a given name of the lists is a
	// name even so ("AYŞE").
	acronym bool
	mask    bool // a person mask
}

// words is a text cut into words.
type words struct {
	s  string
	ws []word
}

func scanWords(s string) words {
	lines := loudLines(s)
	idx := wordRe.FindAllStringIndex(s, -1)
	out := words{s: s, ws: make([]word, 0, len(idx))}
	li := 0
	for _, m := range idx {
		for li < len(lines)-1 && m[0] > lines[li].end {
			li++
		}
		w := word{start: m[0], end: m[1]}
		text := s[m[0]:m[1]]
		if text == maskPerson {
			w.mask = true
			out.ws = append(out.ws, w)
			continue
		}
		if i := strings.IndexAny(text, "'’"); i > 0 {
			_, n := utf8.DecodeRuneInString(text[i:])
			w.suffix, w.tail, text = true, nameKey(text[i+n:]), text[:i]
		}
		w.key = nameKey(strings.TrimSuffix(text, "."))
		r, _ := utf8.DecodeRuneInString(text)
		letters, upper := countLetters(text)
		w.capital = unicode.IsUpper(r)
		w.upper = letters > 1 && upper == letters
		w.acronym = w.upper && letters <= 5 && !lines[li].loud
		out.ws = append(out.ws, w)
	}
	return out
}

// countLetters counts the letters of s and its upper-case letters.
func countLetters(s string) (letters, upper int) {
	for _, r := range s {
		if unicode.IsLetter(r) {
			letters++
			if unicode.IsUpper(r) {
				upper++
			}
		}
	}
	return letters, upper
}

// line is one line of a text: its end (byte offset) and whether it is
// written in capitals (most of its letters, eight at least), where a word
// in capitals is a word, not an acronym.
type line struct {
	end  int
	loud bool
}

// loudLines cuts s into lines (never empty).
func loudLines(s string) []line {
	var lines []line
	start := 0
	for start <= len(s) {
		end := strings.IndexByte(s[start:], '\n')
		if end < 0 {
			end = len(s)
		} else {
			end += start
		}
		letters, upper := countLetters(s[start:end])
		lines = append(lines, line{end: end, loud: letters >= 8 && upper*10 >= letters*7})
		start = end + 1
	}
	return lines
}

// linked reports whether words i and i+1 follow each other on one line,
// spaces only between them.
func (t words) linked(i int) bool {
	if i < 0 || i+1 >= len(t.ws) {
		return false
	}
	gap := t.s[t.ws[i].end:t.ws[i+1].start]
	return gap != "" && strings.Trim(gap, " \t") == ""
}

// joined reports whether words i and i+1 are joined by "&".
func (t words) joined(i int) bool {
	if i < 0 || i+1 >= len(t.ws) {
		return false
	}
	return strings.TrimSpace(t.s[t.ws[i].end:t.ws[i+1].start]) == "&"
}

func (w word) common() bool {
	if commonWords[w.key] {
		return true
	}
	for _, p := range commonPrefixes {
		if strings.HasPrefix(w.key, p) {
			return true
		}
	}
	return false
}

func (w word) role() bool {
	if roleExact[w.key] {
		return true
	}
	for _, p := range rolePrefixes {
		if strings.HasPrefix(w.key, p) {
			return true
		}
	}
	return false
}

// cue reports whether w is a word of the heuristic's own (never a name).
func (w word) cue() bool {
	return w.role() || honorifics[w.key] || afterNameWords[w.key] || connectors[w.key] || w.key == "memory" ||
		w.key == "memoriam"
}

// nameLike reports whether w may be a word of a person's name: a
// capitalised word that is not a mask, an acronym, a common, event, place
// or cue word, nor a public figure's.
func (w word) nameLike() bool { return !w.acronym && w.plainName() }

// plainName is nameLike without the acronym rule.
func (w word) plainName() bool {
	return w.capital && !w.mask && !w.common() && !eventWords[w.key] && !placeWords[w.key] && !w.cue() &&
		!publicFigures[w.key]
}

// surnameLike reports whether w may follow the given name g as a surname:
// a name-like word, a word in capitals after a name in capitals ("AYŞE
// KAYA"), or a common word that is a frequent surname ("Kara").
func (w word) surnameLike(g word) bool {
	switch {
	case w.nameLike(), g.upper && w.upper && w.plainName():
		return true
	}
	return w.capital && !w.mask && !w.acronym && surnames[w.key] && !eventWords[w.key] && !placeWords[w.key]
}

// placeAhead[i]: a place or institution word follows word i in its run of
// capitalised words (no suffix between: "Örnek'in Okulu" is a person's).
func (t words) placeAhead() []bool {
	out := make([]bool, len(t.ws))
	for i := len(t.ws) - 2; i >= 0; i-- {
		next := t.ws[i+1]
		out[i] = !t.ws[i].suffix && t.linked(i) && next.capital && (placeWords[next.key] || out[i+1])
	}
	return out
}

// spanFrom returns the name-like words from word i on, at most n (a
// suffixed word ends the span); to < from when word i is not name-like.
func (t words) spanFrom(i, n int) (from, to int) {
	from, to = i, i-1
	for j := i; j < len(t.ws) && j-i < n && (j == i || t.linked(j-1)) && t.ws[j].nameLike(); j++ {
		to = j
		if t.ws[j].suffix {
			break
		}
	}
	return from, to
}

// spanTo returns the name-like words up to word i, at most n (only word
// i may carry a suffix); to < from when word i is not name-like.
func (t words) spanTo(i, n int) (from, to int) {
	from, to = i+1, i
	for j := i; j >= 0 && i-j < n && (j == i || t.linked(j)) && t.ws[j].nameLike() && (j == i || !t.ws[j].suffix); j-- {
		from = j
	}
	return from, to
}

// spanAfter is spanFrom the word after word i, on its line.
func (t words) spanAfter(i, n int) (int, int) {
	if !t.linked(i) {
		return 0, -1
	}
	return t.spanFrom(i+1, n)
}

// spanBefore is spanTo the word before word i, on its line.
func (t words) spanBefore(i, n int) (int, int) {
	if !t.linked(i - 1) {
		return 0, -1
	}
	return t.spanTo(i-1, n)
}

// publicFigure reports whether words from..to are a public figure's name
// (publicFigures).
func (t words) publicFigure(from, to int) bool {
	keys := make([]string, 0, to-from+1)
	for j := from; j <= to; j++ {
		keys = append(keys, t.ws[j].key)
		if publicFigures[strings.Join(keys, " ")] {
			return true
		}
	}
	return false
}

// personMarks marks the words of t that are part of a person's name
// (maskNames' heuristic; masks already in the text are marked).
func (t words) personMarks() []bool {
	n := len(t.ws)
	marked := make([]bool, n)
	for i, w := range t.ws {
		marked[i] = w.mask
	}
	exempt := t.placeAhead()
	mark := func(from, to int) bool {
		if to < from || t.publicFigure(from, to) {
			return false
		}
		changed := false
		for j := from; j <= to; j++ {
			if !exempt[j] && !marked[j] {
				marked[j], changed = true, true
			}
		}
		return changed
	}
	t.markGivenNames(exempt, mark)
	for i, w := range t.ws {
		switch {
		case w.mask:
		case w.role():
			from, to := t.spanAfter(i, 3)
			if weakRoles[w.key] && to-from < 1 {
				continue
			}
			mark(from, to)
		case talkWords[w.key] && i > 0 && t.linked(i-1) && comitative[t.ws[i-1].tail]:
			mark(t.spanTo(i-1, 3)) // "Örnek Kişi'yle söyleşi"
		case w.key == "memoriam" || (w.key == "of" && i > 0 && t.ws[i-1].key == "memory" && t.linked(i-1)):
			mark(t.spanAfter(i, 3))
		}
		if honorifics[w.key] || afterNameWords[w.key] {
			mark(t.spanBefore(i, 3))
		}
	}
	// A person joined to a masked one ("[kişi] ve Örnek Kişi'nin",
	// "[kişi] & Örnek Kişi").
	for changed := true; changed; {
		changed = false
		for i := 0; i+1 < n; i++ {
			conn := connectors[t.ws[i].key] && t.linked(i-1) && t.linked(i)
			switch {
			case conn && marked[i-1] && !marked[i+1]:
				changed = mark(t.spanFrom(i+1, 3)) || changed
			case conn && marked[i+1] && !marked[i-1]:
				changed = mark(t.spanTo(i-1, 3)) || changed
			case t.joined(i) && marked[i] && !marked[i+1]:
				changed = mark(t.spanFrom(i+1, 3)) || changed
			case t.joined(i) && marked[i+1] && !marked[i]:
				changed = mark(t.spanTo(i, 3)) || changed
			}
		}
	}
	return marked
}

// markGivenNames marks a given name of the lists with the given names and
// up to two surname-like words after it: always for a name of
// firstNames, before a known surname (or an "-oğlu" one) for an ambiguous
// one alone.
func (t words) markGivenNames(exempt []bool, mark func(from, to int) bool) {
	isName := func(w word) bool {
		return w.capital && !w.mask && !w.common() && (firstNames[w.key] || ambiguousNames[w.key])
	}
	for i := 0; i < len(t.ws); i++ {
		if !isName(t.ws[i]) || exempt[i] {
			continue
		}
		plain := firstNames[t.ws[i].key]
		j := i
		for j-i < 2 && !t.ws[j].suffix && t.linked(j) && isName(t.ws[j+1]) {
			j++
			plain = plain || firstNames[t.ws[j].key]
		}
		k := j
		for k-j < 2 && !t.ws[k].suffix && t.linked(k) && t.ws[k+1].surnameLike(t.ws[i]) {
			k++
		}
		switch {
		case plain:
			mark(i, k)
		case k > j && (surnames[t.ws[j+1].key] || strings.HasSuffix(t.ws[j+1].key, "oglu")):
			mark(i, k)
		}
		i = k
	}
}

// maskNames replaces every run of marked words (personMarks) with one
// person mask.
func maskNames(s string) string {
	t := scanWords(s)
	marked := t.personMarks()
	var b strings.Builder
	last := 0
	for i := 0; i < len(t.ws); i++ {
		if !marked[i] {
			continue
		}
		j := i
		for j+1 < len(t.ws) && marked[j+1] && t.linked(j) {
			j++
		}
		b.WriteString(s[last:t.ws[i].start])
		b.WriteString(maskPerson)
		last = t.ws[j].end
		i = j
	}
	b.WriteString(s[last:])
	return b.String()
}

// ---- titles

// titleNamesPerson reports whether an event's title may name a person: it
// carries a mask, the mask finds a person in it, two name-like words come
// before a performance word ("Örnek Kişioğlu Konseri") or a run of
// name-like words ends in a possessive ("Örnek Kişi'nin"). Such an event
// is never public before a platform admin looked at it (BE-219, saha
// testi B-15): broader than the mask, since its cost is a review, not a
// lost event.
func titleNamesPerson(title string) bool {
	if hasMask(title) || hasMask(maskPersonalData(title)) {
		return true
	}
	t := scanWords(title)
	for i, w := range t.ws {
		if performanceWords[w.key] {
			if from, to := t.spanBefore(i, 3); to-from >= 1 {
				return true
			}
		}
		if w.suffix && w.nameLike() && t.linked(i-1) && t.ws[i-1].nameLike() {
			return true
		}
	}
	return false
}

// titleNoise are the connector words a title keeps after a mask is taken
// out of it ("[kişi] ile Söyleşi" → "Söyleşi").
var titleNoise = map[string]bool{"ile": true, "İle": true, "with": true, "ve": true, "and": true, "&": true, "-": true,
	"–": true, ":": true, ",": true}

// cleanTitle removes the masks and their dangling connectors from a title
// and collapses its spaces.
func cleanTitle(s string) string {
	for _, m := range masks {
		s = strings.ReplaceAll(s, m, " ")
	}
	words := strings.Fields(s)
	for len(words) > 0 && titleNoise[words[0]] {
		words = words[1:]
	}
	for len(words) > 0 && titleNoise[words[len(words)-1]] {
		words = words[:len(words)-1]
	}
	return strings.TrimFunc(strings.Join(words, " "), func(r rune) bool { return unicode.IsPunct(r) && r != ')' && r != '"' })
}

// hasMask reports whether s carries a mask token.
func hasMask(s string) bool {
	for _, m := range masks {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}
