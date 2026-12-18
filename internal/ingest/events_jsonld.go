package ingest

import (
	"cmp"
	"encoding/json"
	"strings"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// The schema.org Event reader (BE-217): many university and club sites
// (WordPress event plugins, Drupal, Eventbrite-like pages) state their
// events as JSON-LD for search engines. Such a page is read in code: name,
// startDate, endDate, location, organizer and url, never the description.
// A cancelled or postponed event is noted as gone (BE-250).

// maxJSONLDDepth bounds the walk of one JSON-LD block.
const maxJSONLDDepth = 6

// jsonLDEvents reads the schema.org Events of a page's JSON-LD blocks.
func jsonLDEvents(p Page, root *html.Node) Parsed {
	set := newEventSet(p)
	base := pageURL(p)
	for _, n := range findAll(root, func(n *html.Node) bool {
		return n.DataAtom == atom.Script && strings.EqualFold(strings.TrimSpace(attr(n, "type")), "application/ld+json")
	}) {
		if n.FirstChild == nil {
			continue
		}
		var v any
		if err := json.Unmarshal([]byte(n.FirstChild.Data), &v); err != nil {
			continue // a broken block is skipped, the page is still read
		}
		walkJSONLD(v, 0, func(m map[string]any) {
			e, off, ok := jsonLDEvent(m)
			if u, _ := m["url"].(string); u != "" && (ok || off) {
				e.URL = sameHostURL(base, u)
				e.Record = ownRecord(p, e.URL)
			}
			switch {
			case off && (e.Record != "" || !e.Start.zero()):
				set.withdraw(cmp.Or(e.Record, recordOfDay(e.Start.Date, tidyTitle(e.Title))), time.Time{})
			case ok:
				set.add(e)
			}
		})
	}
	return set.parsed()
}

// walkJSONLD calls visit for every object of a JSON-LD value: the top
// level, @graph, the items of an ItemList and the values of an array.
func walkJSONLD(v any, depth int, visit func(map[string]any)) {
	if depth > maxJSONLDDepth {
		return
	}
	switch x := v.(type) {
	case []any:
		for _, y := range x {
			walkJSONLD(y, depth+1, visit)
		}
	case map[string]any:
		visit(x)
		for _, k := range []string{"@graph", "itemListElement", "item", "subEvent", "event", "events"} {
			if y, ok := x[k]; ok {
				walkJSONLD(y, depth+1, visit)
			}
		}
	}
}

// jsonLDTypes returns an object's @type values.
func jsonLDTypes(m map[string]any) []string {
	switch t := m["@type"].(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// isEventType reports whether a schema.org type is Event or one of its
// subtypes (MusicEvent, EducationEvent … , Festival, Hackathon).
func isEventType(t string) bool {
	t = strings.TrimPrefix(strings.TrimPrefix(t, "https://schema.org/"), "http://schema.org/")
	return strings.HasSuffix(t, "Event") || t == "Festival" || t == "Hackathon"
}

// jsonLDEvent reads one object as an event: ok=false when it is not an Event
// or has no name or start; off when it is an Event that is cancelled or
// postponed (its name and start, if it states them).
func jsonLDEvent(m map[string]any) (e structuredEvent, off, ok bool) {
	types := jsonLDTypes(m)
	isEvent := false
	for _, t := range types {
		isEvent = isEvent || isEventType(t)
	}
	name, _ := m["name"].(string)
	start, _ := m["startDate"].(string)
	if !isEvent {
		return structuredEvent{}, false, false
	}
	st, ok := parseISOTime(start)
	status, _ := m["eventStatus"].(string)
	if offStatus(status) {
		return structuredEvent{Title: name, Start: st}, true, false
	}
	if name == "" || !ok {
		return structuredEvent{}, false, false
	}
	e = structuredEvent{Title: name, Start: st, Fields: [][2]string{{"name", name}, {"startDate", start}}}
	if raw, _ := m["endDate"].(string); raw != "" {
		if end, ok := parseISOTime(raw); ok {
			e.End = end
			e.Fields = append(e.Fields, [2]string{"endDate", raw})
		}
	}
	if strings.HasSuffix(status, "EventMovedOnline") {
		e.Location = "online"
		e.Fields = append(e.Fields, [2]string{"eventStatus", "online (EventMovedOnline)"})
	} else if loc := jsonLDName(m["location"], true); loc != "" {
		e.Location = loc
		e.Fields = append(e.Fields, [2]string{"location", loc})
	}
	if org := jsonLDName(m["organizer"], false); org != "" {
		e.Organizer = org
		e.Fields = append(e.Fields, [2]string{"organizer", org})
	}
	e.Category = eventCategory(append(types, name)...)
	return e, false, true
}

// jsonLDName returns the text of a Place or an Organization: a string,
// the object's name (a place's address after it when withAddress), the
// first of an array.
func jsonLDName(v any, withAddress bool) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(stripTags(x))
	case []any:
		for _, y := range x {
			if s := jsonLDName(y, withAddress); s != "" {
				return s
			}
		}
	case map[string]any:
		name, _ := x["name"].(string)
		name = strings.TrimSpace(stripTags(name))
		if !withAddress {
			return name
		}
		var addr string
		switch a := x["address"].(type) {
		case string:
			addr = a
		case map[string]any:
			var parts []string
			for _, k := range []string{"streetAddress", "addressLocality"} {
				if s, _ := a[k].(string); strings.TrimSpace(s) != "" {
					parts = append(parts, strings.TrimSpace(s))
				}
			}
			addr = strings.Join(parts, ", ")
		}
		if addr = strings.TrimSpace(stripTags(addr)); addr != "" && !strings.Contains(name, addr) {
			if name == "" {
				return addr
			}
			return name + ", " + addr
		}
		return name
	}
	return ""
}
