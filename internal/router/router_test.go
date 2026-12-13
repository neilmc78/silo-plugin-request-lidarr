package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/neilmc78/silo-plugin-request-lidarr/internal/lidarr"
)

const mbid = "0b1a2f2e-0b8d-3b0e-a4a9-6d4f2f6c8e21"

// fakeLidarr answers the calls the router makes and records what it was sent.
type fakeLidarr struct {
	mu        sync.Mutex
	library   []map[string]any // GET /album?foreignAlbumId
	album     map[string]any   // GET /album/{id}
	queue     []map[string]any
	added     map[string]any
	monitored []int
	searched  []int
	artist    map[string]any // PUT /artist/{id}
}

func (f *fakeLidarr) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("X-Api-Key") != "key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
		}
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/album":
			reply(f.library)
		case "GET /api/v1/album/lookup":
			if r.URL.Query().Get("term") != "lidarr:"+mbid {
				reply([]any{})
				return
			}
			reply([]map[string]any{{"foreignAlbumId": mbid, "title": "Bad", "artist": map[string]any{"foreignArtistId": "artist-1", "artistName": "Michael Jackson"}}})
		case "GET /api/v1/rootfolder":
			reply([]map[string]any{{"id": 1, "path": "/music", "defaultQualityProfileId": 2, "defaultMetadataProfileId": 3}})
		case "POST /api/v1/album":
			f.added = body
			reply(map[string]any{"id": 42, "foreignAlbumId": mbid, "monitored": true})
		case "PUT /api/v1/album/monitor":
			for _, id := range body["albumIds"].([]any) {
				f.monitored = append(f.monitored, int(id.(float64)))
			}
		case "POST /api/v1/command":
			for _, id := range body["albumIds"].([]any) {
				f.searched = append(f.searched, int(id.(float64)))
			}
			reply(map[string]any{"id": 1})
		case "GET /api/v1/artist/7":
			reply(map[string]any{"id": 7, "monitored": false, "monitorNewItems": "none", "artistName": "Extreme"})
		case "PUT /api/v1/artist/7":
			f.artist = body
			reply(body)
		case "GET /api/v1/album/42":
			if f.album == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			reply(f.album)
		case "GET /api/v1/queue/details":
			reply(f.queue)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newRouter(srv *httptest.Server) (*Router, *pluginv1.RouterConnection) {
	conn := &pluginv1.RouterConnection{Id: "c1", BaseUrl: srv.URL, ApiKey: "key"}
	r := New()
	r.newClient = func(c *pluginv1.RouterConnection) *lidarr.Client { return lidarr.New(c.GetBaseUrl(), c.GetApiKey()) }
	return r, conn
}

func albumRequest(conn *pluginv1.RouterConnection) *pluginv1.FulfillRequest {
	return &pluginv1.FulfillRequest{
		Connections: []*pluginv1.RouterConnection{conn},
		Qualities:   []*pluginv1.RequestedQuality{{Id: "hd"}},
		Request:     &pluginv1.RequestDescriptor{MediaType: "music", Title: "Bad", ExternalIds: map[string]string{"musicbrainz": mbid}},
	}
}

// A new album is added with its artist, which monitors nothing else.
func TestFulfillAddsANewAlbumWithAnUnmonitoredArtist(t *testing.T) {
	f := &fakeLidarr{}
	r, conn := newRouter(f.server(t))
	resp, err := r.Fulfill(t.Context(), albumRequest(conn))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetTargets()) != 1 || resp.GetTargets()[0].GetExternalId() != "42" || resp.GetTargets()[0].GetStatus() != statusQueued {
		t.Fatalf("targets = %v", resp.GetTargets())
	}
	if f.added["monitored"] != true || f.added["addOptions"].(map[string]any)["searchForNewAlbum"] != true {
		t.Fatalf("album = %v", f.added)
	}
	artist := f.added["artist"].(map[string]any)
	if artist["rootFolderPath"] != "/music" || artist["qualityProfileId"] != float64(2) || artist["metadataProfileId"] != float64(3) {
		t.Fatalf("artist placement = %v", artist)
	}
	if artist["addOptions"].(map[string]any)["monitor"] != "none" || artist["monitorNewItems"] != "none" {
		t.Fatalf("artist monitors more than the album: %v", artist)
	}
}

// An album Lidarr has but doesn't monitor is monitored and searched for.
func TestFulfillMonitorsAnAlbumLidarrAlreadyHas(t *testing.T) {
	f := &fakeLidarr{library: []map[string]any{{"id": 42, "artistId": 7, "foreignAlbumId": mbid, "monitored": false, "statistics": map[string]any{"trackFileCount": 0, "trackCount": 10}}}}
	r, conn := newRouter(f.server(t))
	resp, err := r.Fulfill(t.Context(), albumRequest(conn))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetTargets()[0].GetExternalId() != "42" || f.added != nil {
		t.Fatalf("targets = %v, added = %v", resp.GetTargets(), f.added)
	}
	if len(f.monitored) != 1 || len(f.searched) != 1 {
		t.Fatalf("monitored %v, searched %v", f.monitored, f.searched)
	}
	// The artist is monitored so RSS can grab the album; nothing else changes.
	if f.artist["monitored"] != true || f.artist["monitorNewItems"] != "none" {
		t.Fatalf("artist = %v", f.artist)
	}
}

func checkStatus(t *testing.T, r *Router, conn *pluginv1.RouterConnection) *pluginv1.TargetStatus {
	t.Helper()
	resp, err := r.CheckStatus(t.Context(), &pluginv1.CheckStatusRequest{
		Connections: []*pluginv1.RouterConnection{conn},
		Targets:     []*pluginv1.TargetRef{{Quality: "hd", ConnectionId: "c1", ExternalId: "42"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetStatuses()[0]
}

func TestCheckStatusFollowsTheAlbum(t *testing.T) {
	f := &fakeLidarr{album: map[string]any{"id": 42, "monitored": true, "statistics": map[string]any{"trackFileCount": 0, "trackCount": 10}}}
	r, conn := newRouter(f.server(t))

	if st := checkStatus(t, r, conn); st.GetStatus() != statusQueued {
		t.Fatalf("no download: %v", st)
	}
	f.queue = []map[string]any{{"albumId": 42, "size": 1000, "sizeleft": 250, "status": "downloading", "trackedDownloadState": "downloading", "trackedDownloadStatus": "ok"}}
	st := checkStatus(t, r, conn)
	if st.GetStatus() != statusDownloading || st.GetProgress().GetBytesLeft() != 250 || st.GetProgress().GetPhase() != "downloading" {
		t.Fatalf("downloading: %v", st)
	}
	f.queue = nil
	f.album["statistics"] = map[string]any{"trackFileCount": 10, "trackCount": 10}
	if st := checkStatus(t, r, conn); st.GetStatus() != statusCompleted {
		t.Fatalf("all tracks in: %v", st)
	}
	f.album = nil
	if st := checkStatus(t, r, conn); st.GetStatus() != statusFailed {
		t.Fatalf("removed: %v", st)
	}
}
