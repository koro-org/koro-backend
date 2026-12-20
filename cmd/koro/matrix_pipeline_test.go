package main

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"koro/internal/pipeline"
)

// matrixFixtures seeds fixtures/pipeline.yaml (BE-286) into the in-memory
// store installed by useMemStore: an "item" follows an event of the events
// fixtures (the counterpart and the snapshot from the event's row, as the
// service does) or a club ("host"), opened by "creator" and assigned to
// "assignee" when given, stamped matrixOrgTime (its ETag is a constant of
// the matrix file); a "note" is a call note of an item by "author".
func (w *pipelineWiring) matrixFixtures(fx *matrixFixtures) error {
	ctx := context.Background()
	if w.store == nil || w.late == nil {
		return errors.New("pipeline is not built")
	}
	orgOf := map[uuid.UUID]uuid.UUID{} // item → company (items sort before notes)
	for _, f := range fx.Of("pipeline") {
		id, err := fx.ID(f.Name)
		if err != nil {
			return err
		}
		switch f.Kind {
		case "item":
			it, err := w.matrixItem(ctx, fx, f, id)
			if err != nil {
				return fmt.Errorf("fixture %s: %w", f.Name, err)
			}
			orgOf[it.ID] = it.OrgID
		case "note":
			item, err := fx.Ref(f, "item")
			if err != nil {
				return err
			}
			author, err := fx.Ref(f, "author")
			if err != nil {
				return err
			}
			it, err := w.store.GetItem(ctx, orgOf[item], item)
			if err != nil {
				return fmt.Errorf("fixture %s: %w", f.Name, err)
			}
			if _, err := w.store.InsertNote(ctx, pipeline.Note{ID: id, ItemID: it.ID, OrgID: it.OrgID, AuthorUserID: &author,
				Kind: pipeline.NoteCall, Body: "Matris notu (" + f.Name + ")", CreatedAt: matrixOrgTime}); err != nil {
				return fmt.Errorf("fixture %s: %w", f.Name, err)
			}
		default:
			return fmt.Errorf("fixture %s: unknown kind %q", f.Name, f.Kind)
		}
	}
	return nil
}

// matrixItem writes an item fixture.
func (w *pipelineWiring) matrixItem(ctx context.Context, fx *matrixFixtures, f fixture, id uuid.UUID) (pipeline.Item, error) {
	company, err := fx.Ref(f, "company")
	if err != nil {
		return pipeline.Item{}, err
	}
	creator, err := fx.Ref(f, "creator")
	if err != nil {
		return pipeline.Item{}, err
	}
	it := pipeline.Item{ID: id, OrgID: company, Stage: pipeline.StageInterested, CreatedBy: &creator,
		LastActivityAt: matrixOrgTime, CreatedAt: matrixOrgTime, UpdatedAt: matrixOrgTime}
	if _, ok := f.Fields["assignee"]; ok {
		a, err := fx.Ref(f, "assignee")
		if err != nil {
			return pipeline.Item{}, err
		}
		it.AssigneeUserID = &a
	}
	if _, ok := f.Fields["event"]; ok {
		ev, err := fx.Ref(f, "event")
		if err != nil {
			return pipeline.Item{}, err
		}
		e, err := w.late.events.svc.Get(ctx, ev)
		if err != nil {
			return pipeline.Item{}, err
		}
		title, starts := e.Title, e.StartsAt
		it.EventID, it.EventTitleSnapshot, it.EventStartsAtSnapshot, it.HostOrgID = &ev, &title, &starts, e.OrgID
	} else if it.HostOrgID, err = fx.Ref(f, "host"); err != nil {
		return pipeline.Item{}, err
	}
	o, err := w.late.orgs.svc.Get(ctx, it.HostOrgID)
	if err != nil {
		return pipeline.Item{}, err
	}
	it.HostOrgKind = pipeline.HostKind(o.Kind)
	return w.store.InsertItem(ctx, it)
}
