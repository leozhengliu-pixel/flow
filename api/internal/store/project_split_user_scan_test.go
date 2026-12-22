package store

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

// Keep the original two passes as an oracle for both the traversal cost
// and error precedence. Only a verified canonical ID permits a display read.
func twoPassProjectDisplay(ctx context.Context, item metadataLogicalNode, key string, added []string) (bool, error) {
	match, err := coldPublishItemID(ctx, item, key)
	if err != nil {
		return false, err
	}
	if !match {
		return false, errMetadataAggregateStop
	}
	hit := false
	err = item.Children(ctx, func(field reflect.Value, child metadataLogicalNode) error {
		if hit || !metadataAggregateRefreshReplaces("projects", field.String()) {
			return nil
		}
		user, err := metadataAggregateUnwrap(ctx, metadataAggregateStoredNode{child}, true)
		if err != nil || user == nil {
			return err
		}
		id, err := metadataAggregateChild(ctx, user, "ID")
		if err != nil {
			return err
		}
		if id == nil || id.nodeType().Kind() != reflect.String {
			return errMetadataAggregateStop
		}
		for _, candidate := range added {
			hit, err = metadataAggregateStringEqual(ctx, id, candidate)
			if hit || err != nil {
				return err
			}
		}
		return nil
	})
	return hit, err
}

func TestProjectSplitMemberScan(t *testing.T) {
	ctx := t.Context()
	added := []string{"first", "next"}
	user := domain.User{ID: "next"}
	other := domain.User{ID: "Next"}
	projects := []domain.Project{
		{ID: "lead", Lead: &user},
		{ID: "creator", Lead: &other, Creator: &user},
		{ID: "scalar", CreatorID: user.ID, Comments: []domain.Comment{{User: user}}},
		{ID: "case", Creator: &other},
		{ID: "large", Lead: &other, Creator: &user, Description: strings.Repeat("d", metadataLogicalWindowBytes+1)},
	}
	source, err := captureMetadataLogicalSource(ctx, domain.Bootstrap{Projects: projects}, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	field, _, _ := metadataLogicalField("projects")
	visited := 0
	err = source.fields[field].Children(ctx, func(_ reflect.Value, item metadataLogicalNode) error {
		key := projects[visited].ID
		visited++
		want := key == "lead" || key == "creator" || key == "large"
		check := func(c context.Context, frame metadataLogicalNode, id string, hit bool, target error) {
			t.Helper()
			for name, scan := range map[string]func(context.Context, metadataLogicalNode, string, []string) (bool, error){
				"two passes": twoPassProjectDisplay,
				"one pass":   projectReadsInsertedUser,
			} {
				got, err := scan(c, frame, id, added)
				if got != hit || !errors.Is(err, target) {
					t.Fatalf("%s %s key=%s hit=%t want=%t err=%v want=%v", key, name, id, got, hit, err, target)
				}
			}
		}
		check(ctx, item, key, want, nil)
		check(ctx, item, "alias", false, errMetadataAggregateStop)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		check(canceled, item, key, false, context.Canceled)
		if key == "large" {
			return nil
		}

		item.window = nil
		// Count logical spool calls on a non-windowed item. This measures
		// top-level headers independently of storage block cache hits.
		func() {
			counting := metadataLogicalSpoolCounting.Swap(true)
			defer metadataLogicalSpoolCounting.Store(counting)
			calls, bytes := metadataLogicalSpoolReadCalls.Load(), metadataLogicalSpoolReadBytes.Load()
			old, err := twoPassProjectDisplay(ctx, item, key, added)
			if err != nil || old != want {
				t.Fatal("two-pass display", err)
			}
			midCalls, midBytes := metadataLogicalSpoolReadCalls.Load(), metadataLogicalSpoolReadBytes.Load()
			got, err := projectReadsInsertedUser(ctx, item, key, added)
			if err != nil || got != want {
				t.Fatal("one-pass display", err)
			}
			before, after := midCalls-calls, metadataLogicalSpoolReadCalls.Load()-midCalls
			savedBytes := (midBytes - bytes) - (metadataLogicalSpoolReadBytes.Load() - midBytes)
			headers := int64(item.typ.NumField())
			t.Logf("%s spool calls %d -> %d, saved %d bytes", key, before, after, savedBytes)
			if before-after != headers || savedBytes != 16*headers {
				t.Fatalf("expected to eliminate %d field headers", headers)
			}
		}()

		// Damage only a private copy. Lead wins over an unreadable Creator,
		// but neither an invalid key nor a truncated tail may be accepted.
		windowed := item.windowed()
		if windowed.window == nil {
			t.Fatal("missing project read window")
		}
		check(ctx, windowed, key, want, nil)
		if key == "lead" || key == "creator" {
			if err := windowed.Children(ctx, func(name reflect.Value, child metadataLogicalNode) error {
				if name.String() == "Creator" {
					cost := windowed.window.data[child.offset-windowed.offset+8:]
					binary.LittleEndian.PutUint64(cost, binary.LittleEndian.Uint64(cost)|1<<62)
				}
				return nil
			}); err != nil {
				return err
			}
			if key == "lead" {
				check(ctx, windowed, key, true, nil)
			} else {
				check(ctx, windowed, key, false, ErrBoundedMetadataCoverage)
			}
			check(ctx, windowed, "alias", false, errMetadataAggregateStop)
			windowed.size--
			check(ctx, windowed, key, false, io.ErrUnexpectedEOF)
		}
		return nil
	})
	if err != nil || visited != len(projects) {
		t.Fatalf("visited=%d err=%v", visited, err)
	}
}
