package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestBootstrapDerivedLiteralMarker(t *testing.T) {
	literal := "Keep \x00flow-p21-bootstrap-body:" + strings.Repeat("a", 32) + ":7 as ordinary text"
	want := strings.ReplaceAll(literal, "\x00", "")
	for _, repo := range scaleServerTestStores(t) {
		f := issueBootstrapRoutesSeed(t, repo)
		workspace := f.data.Workspace.URLKey
		err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21.sw151_seed", "", nil, func(data *domain.Bootstrap) error {
			for index := range data.Loops {
				if data.Loops[index].ID == f.loop {
					data.Loops[index].Instructions = literal
					data.Loops[index].Description = ""
					data.Loops[index].InstructionsData = nil
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		view, err := repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		if err := view.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
			t.Fatal(err)
		}
		if err := view.ReloadWorkspace(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
		for _, signed := range []bool{false, true} {
			test := issueBootstrapRoutesCase{
				workspace: workspace, development: true,
				status: http.StatusOK, spool: 4 << 20, signed: signed,
			}
			warm, _ := issueBootstrapRoutesServe(t, f, repo, test)
			reloaded, _ := issueBootstrapRoutesServe(t, f, view, test)
			if warm.status != http.StatusOK || reloaded.status != warm.status ||
				!reflect.DeepEqual(warm.header, reloaded.header) || !bytes.Equal(warm.body, reloaded.body) {
				t.Fatal("bootstrap response changed after reload", warm.status, reloaded.status)
			}
			var data domain.Bootstrap
			if err := json.Unmarshal(warm.body, &data); err != nil {
				t.Fatal(err)
			}
			witness := false
			for _, loop := range data.Loops {
				if loop.ID == f.loop && loop.Description == want {
					witness = true
				}
			}
			if !witness {
				t.Fatal("loop description did not preserve the stored instruction text")
			}
		}
	}
}
