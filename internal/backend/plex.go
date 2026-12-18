package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sreenathkc/cliphanger/internal/model"
)

// PlexBackend — CONFIRMED against a live server, per docs/SERVER-NOTES.md.
type PlexBackend struct {
	client *http.Client
}

func NewPlexBackend() *PlexBackend {
	return &PlexBackend{client: newHTTPClient()}
}

func (b *PlexBackend) Kind() model.ServerKind { return model.KindPlex }

// plexMetadataResponse is deliberately narrow — only the fields this
// backend actually reads. ratingKey itself is NOT decoded here (this
// backend is handed the ratingKey as itemID already); if a future
// change needs it, remember docs/SERVER-NOTES.md's confirmed trap:
// "ratingKey comes back as a JSON string in some responses and an Int
// in others. Accept either."
type plexMetadataResponse struct {
	MediaContainer struct {
		Metadata []struct {
			// title (2026-09-22): plain top-level field on every Plex
			// metadata entry, same response this backend already fetches
			// to resolve the file — see ResolvedSource.Title's own doc
			// comment.
			Title string `json:"title"`
			Media []struct {
				Part []struct {
					Key string `json:"key"`
				} `json:"Part"`
			} `json:"Media"`
		} `json:"Metadata"`
	} `json:"MediaContainer"`
}

func (b *PlexBackend) Resolve(ctx context.Context, server model.Server, itemID string) (ResolvedSource, error) {
	// itemID/PlexToken escaped (2026-08-24, real finding from a security
	// review) — this was building the URL by raw string interpolation,
	// the one place in the three backends that didn't already follow
	// Kodi's own established url.PathEscape/QueryEscape convention for
	// exactly this. Low real-world severity given a caller already needs
	// a valid ClipHanger API key to reach this at all (same trust level
	// this whole service already assumes — see docs/DECISIONS.md), but a
	// genuinely wrong pattern regardless: an itemID containing `?`, `#`,
	// or similar could otherwise mangle the request in ways that have
	// nothing to do with malice — a legitimately weird itemID breaking a
	// request silently and confusingly is reason enough on its own.
	metaURL := fmt.Sprintf("http://%s:%d/library/metadata/%s?X-Plex-Token=%s",
		server.Host, server.Port, url.PathEscape(itemID), url.QueryEscape(server.PlexToken))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return ResolvedSource{}, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return ResolvedSource{}, TransportError(model.KindPlex, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	// Mapped to one plain sentence (2026-12-16) — see sourcecheck.go.
	if se := StatusError(model.KindPlex, resp.StatusCode, "this item"); se != nil {
		return ResolvedSource{}, se
	}

	var parsed plexMetadataResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		// Surface the raw body, not a bare decode error — CLAUDE.md:
		// "when a response doesn't decode, surface the raw body in the
		// error rather than a bare decode failure. That practice caught
		// several wrong assumptions during DemoFlex's development."
		return ResolvedSource{}, fmt.Errorf("decoding Plex metadata for item %s: %w — body: %s", itemID, err, truncate(body, 300))
	}
	if len(parsed.MediaContainer.Metadata) == 0 ||
		len(parsed.MediaContainer.Metadata[0].Media) == 0 ||
		len(parsed.MediaContainer.Metadata[0].Media[0].Part) == 0 {
		return ResolvedSource{}, fmt.Errorf("Plex item %s has no Media/Part in its metadata — body: %s", itemID, truncate(body, 300))
	}

	// partKey itself stays unescaped — it's Plex's OWN response (already
	// a correctly-formed URL path segment, e.g. "/library/parts/12345/
	// file.mkv"), not client-supplied, so it's the same trusted-server-
	// data case Kodi's own resolved file path is, not the itemID case
	// above. Only the token (still ours to get right) gets escaped.
	partKey := parsed.MediaContainer.Metadata[0].Media[0].Part[0].Key
	streamURL := fmt.Sprintf("http://%s:%d%s?X-Plex-Token=%s", server.Host, server.Port, partKey, url.QueryEscape(server.PlexToken))
	return ResolvedSource{URL: streamURL, Title: parsed.MediaContainer.Metadata[0].Title}, nil
}

func (b *PlexBackend) TestConnection(ctx context.Context, server model.Server) error {
	identityURL := fmt.Sprintf("http://%s:%d/identity", server.Host, server.Port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, identityURL, nil)
	if err != nil {
		return err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return TransportError(model.KindPlex, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Plex server responded %d", resp.StatusCode)
	}
	return nil
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}

// plexGetJSON GETs path (which must already carry its own query, if
// any) with the stored token and decodes the JSON body into out.
// Failures come back as *SourceError so a health check can tell a
// refused sign-in from a server that didn't answer.
func (b *PlexBackend) plexGetJSON(ctx context.Context, server model.Server, path, what string, out interface{}) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	u := fmt.Sprintf("http://%s:%d%s%sX-Plex-Token=%s", server.Host, server.Port, path, sep, url.QueryEscape(server.PlexToken))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return TransportError(model.KindPlex, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if se := StatusError(model.KindPlex, resp.StatusCode, what); se != nil {
		return se
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decoding Plex %s: %w — body: %s", path, err, truncate(body, 300))
	}
	return nil
}

type plexItemsResponse struct {
	MediaContainer struct {
		Directory []struct {
			Key  string `json:"key"`
			Type string `json:"type"`
		} `json:"Directory"`
		Metadata []struct {
			Media []struct {
				Part []struct {
					Key string `json:"key"`
				} `json:"Part"`
			} `json:"Media"`
		} `json:"Metadata"`
	} `json:"MediaContainer"`
}

func (r plexItemsResponse) firstPartKey() string {
	for _, m := range r.MediaContainer.Metadata {
		for _, media := range m.Media {
			for _, part := range media.Part {
				if part.Key != "" {
					return part.Key
				}
			}
		}
	}
	return ""
}

// CheckHealth tests what a capture actually needs, in order (2026-12-16):
// the server answers (/identity, no token), ClipHanger's token is
// accepted (/library/sections), and a real video file can be read
// (the first Part of a recently added item, read exactly the way a
// capture reads it — see CheckSource). The last step matters on its
// own: in the incident that motivated this, the library API still
// answered while /library/parts refused the stale token with 503.
func (b *PlexBackend) CheckHealth(ctx context.Context, server model.Server) model.ServerHealth {
	h := model.ServerHealth{CheckedAt: time.Now().UTC()}

	if err := b.TestConnection(ctx, server); err != nil {
		if se, ok := AsSourceError(err); ok {
			return withProblem(h, se)
		}
		// Answered, just not with 200 — still reachable; let the
		// authenticated step below say what's actually wrong.
	}
	h.Reachable = true

	var sections plexItemsResponse
	if err := b.plexGetJSON(ctx, server, "/library/sections", "the library", &sections); err != nil {
		return withStepError(h, err, stepSignIn)
	}
	h.SignedIn = model.Bool(true)

	var recent plexItemsResponse
	partKey := ""
	if err := b.plexGetJSON(ctx, server, "/library/recentlyAdded?X-Plex-Container-Start=0&X-Plex-Container-Size=5", "recently added items", &recent); err == nil {
		partKey = recent.firstPartKey()
	}
	// recentlyAdded can list only seasons/albums (no Media of their
	// own), so fall back to the first movie or episode of each section.
	for _, dir := range sections.MediaContainer.Directory {
		if partKey != "" {
			break
		}
		typeNum := map[string]string{"movie": "1", "show": "4"}[dir.Type]
		if typeNum == "" {
			continue
		}
		var items plexItemsResponse
		path := fmt.Sprintf("/library/sections/%s/all?type=%s&X-Plex-Container-Start=0&X-Plex-Container-Size=1", url.PathEscape(dir.Key), typeNum)
		if err := b.plexGetJSON(ctx, server, path, "the library", &items); err == nil {
			partKey = items.firstPartKey()
		}
	}
	if partKey == "" {
		h.Message = "Signed in, but there's no video in the library to test reading with yet."
		return h
	}

	src := ResolvedSource{URL: fmt.Sprintf("http://%s:%d%s?X-Plex-Token=%s", server.Host, server.Port, partKey, url.QueryEscape(server.PlexToken))}
	if err := CheckSource(ctx, model.KindPlex, src); err != nil {
		return withStepError(h, err, stepReadFiles)
	}
	h.CanReadFiles = model.Bool(true)
	return h
}
