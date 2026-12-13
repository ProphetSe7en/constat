package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/client"
)

// Cleanup removes only unused volumes without a name, the dry run counts
// the same ones, and a named volume is reported as kept.
func TestVolumeCleanupLeavesNamedVolumes(t *testing.T) {
	var pruneFilter string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/volumes/prune"):
			pruneFilter = r.URL.Query().Get("filters")
			w.Write([]byte(`{"VolumesDeleted":["a1"],"SpaceReclaimed":5}`))
		case strings.HasSuffix(r.URL.Path, "/volumes"):
			w.Write([]byte(`{"Volumes":[
				{"Name":"a1","Labels":{"com.docker.volume.anonymous":""}},
				{"Name":"a2","Labels":{"com.docker.volume.anonymous":""}},
				{"Name":"db-data","Labels":null}]}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Write([]byte(`[{"Id":"c","Names":["/app"],"Mounts":[{"Type":"volume","Name":"a2"}]}]`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.41"))
	if err != nil {
		t.Fatal(err)
	}
	app := &App{docker: cli}
	ic := &ImageCleaner{docker: cli, app: app}

	rec := httptest.NewRecorder()
	app.handleListVolumes(rec, httptest.NewRequest("GET", "/api/volumes", nil))
	var got struct{ InUse, Unused, Kept int }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.InUse != 1 || got.Unused != 2 || got.Kept != 1 {
		t.Errorf("list: %+v", got)
	}

	ic.runCleanup(context.Background(), false, false, true, true)
	if n := ic.GetLastResult().VolumesDeleted; n != 1 || pruneFilter != "" {
		t.Errorf("dry run: %d volumes, prune called with %q", n, pruneFilter)
	}
	ic.runCleanup(context.Background(), false, false, true, false)
	if !strings.Contains(pruneFilter, anonymousVolumeLabel) {
		t.Errorf("scheduled run may remove named volumes: filter %q", pruneFilter)
	}
	pruneFilter = ""
	app.handlePruneVolumes(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/volumes/prune", nil))
	if !strings.Contains(pruneFilter, anonymousVolumeLabel) {
		t.Errorf("Delete all may remove named volumes: filter %q", pruneFilter)
	}
}
