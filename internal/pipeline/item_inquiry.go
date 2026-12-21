package pipeline

import (
	"context"
	"fmt"
	"uuid"

	"koro/internal/messaging"
)

// inquiryTarget is what an inquiry linked to the record is about, the target
// its own events link by (handleInquirySent): the record's event or, on a
// club-level record, the counterpart itself. A deleted event's record has
// none (zero).
func (it Item) inquiryTarget() (event *uuid.UUID, host uuid.UUID) {
	if it.EventID == nil && it.EventTitleSnapshot == nil {
		host = it.HostOrgID
	}
	return it.EventID, host
}

// linkInquiries adds to each of the company orgID's records the company's
// inquiry about it (BE-292), in one read for the whole list. The readers of
// a record are the readers of the company's inquiries (cmm, cma: 03 §5.9,
// §5.26), so no further decision is asked.
func (s *service) linkInquiries(ctx context.Context, orgID uuid.UUID, views []ItemView) error {
	var events, hosts []uuid.UUID
	for _, v := range views {
		event, host := v.Item.inquiryTarget()
		if event != nil {
			events = appendOnce(events, *event)
		} else if host != uuid.Nil() {
			hosts = appendOnce(hosts, host)
		}
	}
	if len(events)+len(hosts) == 0 {
		return nil
	}
	links, err := s.d.Inquiries.CurrentInquiries(ctx, orgID, events, hosts)
	if err != nil {
		return fmt.Errorf("pipeline: the records' inquiries: %w", err)
	}
	byEvent, byHost := map[uuid.UUID]*messaging.InquiryLink{}, map[uuid.UUID]*messaging.InquiryLink{}
	for i, l := range links {
		if l.EventID != nil {
			byEvent[*l.EventID] = &links[i]
		} else {
			byHost[l.HostOrgID] = &links[i]
		}
	}
	for i := range views {
		if event, host := views[i].Item.inquiryTarget(); event != nil {
			views[i].Inquiry = byEvent[*event]
		} else {
			views[i].Inquiry = byHost[host]
		}
	}
	return nil
}
