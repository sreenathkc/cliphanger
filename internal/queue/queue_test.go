package queue

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sreenathkc/cliphanger/internal/backend"
	"github.com/sreenathkc/cliphanger/internal/model"
	"github.com/sreenathkc/cliphanger/internal/store"
)

// A capture against a Plex server whose stored sign-in is refused for
// the file itself (the 2026-12-16 incident) must fail BEFORE ffmpeg,
// with the one-sentence message as the job's error, and mark the
// server's health accordingly.
func TestStaleSignInFailsJobBeforeFFmpeg(t *testing.T) {
	const token = "SECRET-PLEX-TOKEN"
	plex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/library/metadata/42":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"MediaContainer": map[string]interface{}{
				"Metadata": []interface{}{map[string]interface{}{
					"title": "Test Movie",
					"Media": []interface{}{map[string]interface{}{"Part": []map[string]string{{"key": "/library/parts/7/file.mkv"}}}},
				}},
			}})
		case strings.HasPrefix(r.URL.Path, "/library/parts/"):
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer plex.Close()
	u, _ := url.Parse(plex.URL)
	port, _ := strconv.Atoi(u.Port())

	// No ffmpeg on PATH: if the job got as far as running it, the
	// error would be an exec failure instead of the expected message.
	t.Setenv("PATH", t.TempDir())

	st, err := store.Open(filepath.Join(t.TempDir(), "cliphanger.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := st.PutServer(model.Server{Kind: model.KindPlex, Name: "Plex", Host: u.Hostname(), Port: port, PlexToken: token})
	if err != nil {
		t.Fatal(err)
	}
	// The last full check found the library API accepting the token.
	_ = st.RecordServerHealth(srv.ID, model.ServerHealth{Reachable: true, SignedIn: model.Bool(true), CanReadFiles: model.Bool(true)})
	srv, _ = st.GetServer(srv.ID)
	st.SubmitJob(model.Job{CaptureID: "cap-1", Source: model.Source{ServerID: srv.ID, ItemID: "42"}, TimestampSeconds: 60}, false)
	job, ok := st.NextQueued()
	if !ok {
		t.Fatal("no queued job")
	}

	q := New(st, backend.NewRegistry(backend.NewPlexBackend()), t.TempDir(), 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	q.process(context.Background(), job)

	got, _ := st.GetJob("cap-1")
	want := "Plex refused ClipHanger's sign-in (HTTP 503). It may have expired: open Setup and use Sign in with Plex again."
	if got.State != model.StateFailed || got.Error != want {
		t.Fatalf("job: state %q error %q", got.State, got.Error)
	}
	if strings.Contains(got.ResolvedSource, token) || got.Title != "Test Movie" {
		t.Errorf("resolvedSource %q title %q", got.ResolvedSource, got.Title)
	}

	s, _ := st.GetServer(srv.ID)
	if s.Health == nil || !s.Health.Reachable || s.Health.Problem != backend.ProblemSignIn ||
		s.Health.CanReadFiles == nil || *s.Health.CanReadFiles || s.Health.Message != want ||
		s.Health.SignedIn == nil || !*s.Health.SignedIn {
		t.Errorf("server health: %+v", s.Health)
	}
}
