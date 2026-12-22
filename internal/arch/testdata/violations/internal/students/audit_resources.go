// The ways a resource type reaches the audit log, and two the rule cannot
// follow (TestArch_AuditResourceTypesListed). Parsed, never compiled.
package students

import (
	"koro/internal/audit"
	"koro/internal/platform/web"
)

const resourceConstant = "by_constant"

func auditOf(typ string) audit.Event { return audit.Event{ResourceType: string(typ)} }

func auditAll(ev audit.Event) []audit.Event {
	local := "by_local"
	ev.ResourceType = "by_assignment"
	return []audit.Event{
		ev,
		{ResourceType: "by_literal"},
		{ResourceType: resourceConstant},
		{ResourceType: web.ResourceImported},
		{ResourceType: local},
		auditOf("by_helper"),
	}
}

func auditDynamic(r row) audit.Event { return audit.Event{ResourceType: r.kind} }

func auditUncalled(typ string) audit.Event { return audit.Event{ResourceType: typ} }
