package audit

import (
	"reflect"
	"slices"
	"testing"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
)

// TestAuditEventDTO_ListsResourceTypes (BE-312): the contract lists the
// resource types in an extension and leaves the field an open string, since
// an old event may carry a type that is not listed.
func TestAuditEventDTO_ListsResourceTypes(t *testing.T) {
	t.Parallel()
	reg := huma.NewMapRegistry("#/components/schemas/", huma.DefaultSchemaNamer)
	s := huma.SchemaFromType(reg, reflect.TypeFor[AuditEventDTO]())
	if s.Ref != "" {
		s = reg.SchemaFromRef(s.Ref)
	}
	p := s.Properties["resource_type"]
	if got, _ := p.Extensions[ExtResourceTypes].([]string); !slices.Equal(got, ResourceTypes()) || len(got) == 0 {
		t.Errorf("%s = %v, want %v", ExtResourceTypes, got, ResourceTypes())
	}
	if p.Enum != nil || p.Pattern != "" {
		t.Errorf("resource_type is closed: enum %v, pattern %q", p.Enum, p.Pattern)
	}
	if got := toAuditEventDTO(View{ResourceType: "retired_type"}); got.ResourceType != "retired_type" {
		t.Errorf("an unlisted type is read as %q", got.ResourceType)
	}
}

// TestAuditEventDTO_CarriesTheRecordID (BE-127): every audit list item has
// the stable record ID, the key of client lists and deep links.
func TestAuditEventDTO_CarriesTheRecordID(t *testing.T) {
	t.Parallel()
	id := uuid.NewV7()
	if got := toAuditEventDTO(View{ID: id, Action: "orgs.org.update"}); got.EventID != id {
		t.Fatalf("event_id = %v, want %v", got.EventID, id)
	}
	l := toAuditEventList(Page[View]{Items: []View{{ID: id}}}, "")
	if len(l.Items) != 1 || l.Items[0].EventID != id {
		t.Fatalf("list = %+v", l.Items)
	}
}
