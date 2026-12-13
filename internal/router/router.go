// Package router implements Silo's request_router.v1 capability with Lidarr:
// an approved album request becomes a monitored album in Lidarr, which then
// searches for it and hands the release to its download client.
package router

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/neilmc78/silo-plugin-request-lidarr/internal/lidarr"
)

// Host-normalized target statuses.
const (
	statusQueued      = "queued"
	statusDownloading = "downloading"
	statusCompleted   = "completed"
	statusFailed      = "failed"
)

// Connection config keys. Each is a dropdown Lidarr fills; empty means the
// first root folder and its default profiles.
const (
	configRootFolder      = "root_folder"
	configQualityProfile  = "quality_profile"
	configMetadataProfile = "metadata_profile"
)

// Router serves RequestRouter.
type Router struct {
	pluginv1.UnimplementedRequestRouterServer

	// newClient builds the Lidarr client for a connection. Tests point it at
	// a fake Lidarr.
	newClient func(conn *pluginv1.RouterConnection) *lidarr.Client
}

var _ pluginv1.RequestRouterServer = (*Router)(nil)

// New returns a router that talks to the Lidarr servers Silo passes in.
func New() *Router {
	return &Router{newClient: func(conn *pluginv1.RouterConnection) *lidarr.Client {
		return lidarr.New(conn.GetBaseUrl(), conn.GetApiKey())
	}}
}

func configString(conn *pluginv1.RouterConnection, key string) string {
	return strings.TrimSpace(conn.GetConfig().GetFields()[key].GetStringValue())
}

// Fulfill adds the album to Lidarr, monitored, and starts a search. An album
// Lidarr already has is monitored and searched for; nothing else of its
// artist is touched. Every requested quality maps to the same Lidarr album,
// since Lidarr's quality profile picks the release.
//
// A connection or key failure returns an error so Silo retries. A failure
// Lidarr explains (an album its metadata server does not know) fails the
// targets, since the same call would fail the same way.
func (r *Router) Fulfill(ctx context.Context, req *pluginv1.FulfillRequest) (*pluginv1.FulfillResponse, error) {
	resp := &pluginv1.FulfillResponse{}
	conns := req.GetConnections()
	if len(conns) == 0 {
		resp.Message = "no Lidarr server configured"
		return resp, nil
	}
	conn := conns[0]
	client := r.newClient(conn)
	qualities := req.GetQualities()
	if len(qualities) == 0 {
		qualities = []*pluginv1.RequestedQuality{{}}
	}
	targets := func(albumID int, status, message string) *pluginv1.FulfillResponse {
		external := ""
		if albumID > 0 {
			external = strconv.Itoa(albumID)
		}
		for _, q := range qualities {
			resp.Targets = append(resp.Targets, &pluginv1.FulfillmentTarget{
				Quality:        q.GetId(),
				ConnectionId:   conn.GetId(),
				ExternalId:     external,
				Status:         status,
				ExternalStatus: status,
				Message:        message,
			})
		}
		return resp
	}

	d := req.GetRequest()
	mbid := strings.ToLower(strings.TrimSpace(d.GetExternalIds()["musicbrainz"]))
	if d.GetMediaType() != "music" || mbid == "" {
		return targets(0, statusFailed, "Lidarr takes albums only: the request names no MusicBrainz album."), nil
	}

	existing, err := client.AlbumByForeignID(ctx, mbid)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.Statistics != nil && complete(existing.Statistics) {
			return targets(existing.ID, statusCompleted, "Lidarr already has every track."), nil
		}
		if !existing.Monitored {
			if err := client.MonitorAlbum(ctx, existing.ID); err != nil {
				return nil, err
			}
		}
		// An unmonitored artist's albums are never grabbed from RSS, so a
		// release that turns up later would be missed.
		if existing.ArtistID > 0 {
			if err := client.MonitorArtist(ctx, existing.ArtistID); err != nil {
				return nil, err
			}
		}
		if err := client.SearchAlbum(ctx, existing.ID); err != nil {
			return nil, err
		}
		return targets(existing.ID, statusQueued, "Already in Lidarr; monitored and searching."), nil
	}

	looked, err := client.LookupAlbum(ctx, mbid)
	var apiErr *lidarr.APIError
	switch {
	case errors.Is(err, lidarr.ErrNotFound):
		return targets(0, statusFailed, "Lidarr's metadata server does not know this album."), nil
	case errors.As(err, &apiErr):
		return targets(0, statusFailed, "Lidarr could not look the album up: "+apiErr.Error()), nil
	case err != nil:
		return nil, err
	}
	opts, err := r.addOptions(ctx, client, conn)
	if err != nil {
		return nil, err
	}
	added, err := client.AddAlbum(ctx, looked, opts)
	switch {
	case errors.As(err, &apiErr):
		return targets(0, statusFailed, "Lidarr refused the album: "+apiErr.Error()), nil
	case err != nil:
		return nil, err
	}
	return targets(added.ID, statusQueued, ""), nil
}

// addOptions resolves the root folder and profiles for a new artist: the
// chosen ones, else the first root folder and its defaults, else the first
// profile Lidarr lists.
func (r *Router) addOptions(ctx context.Context, client *lidarr.Client, conn *pluginv1.RouterConnection) (lidarr.AddOptions, error) {
	var opts lidarr.AddOptions
	folders, err := client.RootFolders(ctx)
	if err != nil {
		return opts, err
	}
	if len(folders) == 0 {
		return opts, errors.New("lidarr has no root folder; add one in Lidarr under Settings › Media Management")
	}
	folder := folders[0]
	if want := configString(conn, configRootFolder); want != "" {
		for _, f := range folders {
			if f.Path == want {
				folder = f
				break
			}
		}
	}
	opts.RootFolderPath = folder.Path
	opts.QualityProfileID, _ = strconv.Atoi(configString(conn, configQualityProfile))
	opts.MetadataProfileID, _ = strconv.Atoi(configString(conn, configMetadataProfile))
	if opts.QualityProfileID == 0 {
		opts.QualityProfileID = folder.DefaultQualityProfileID
	}
	if opts.MetadataProfileID == 0 {
		opts.MetadataProfileID = folder.DefaultMetadataProfileID
	}
	if opts.QualityProfileID == 0 {
		profiles, err := client.QualityProfiles(ctx)
		if err != nil {
			return opts, err
		}
		if len(profiles) > 0 {
			opts.QualityProfileID = profiles[0].ID
		}
	}
	if opts.MetadataProfileID == 0 {
		profiles, err := client.MetadataProfiles(ctx)
		if err != nil {
			return opts, err
		}
		if len(profiles) > 0 {
			opts.MetadataProfileID = profiles[0].ID
		}
	}
	return opts, nil
}

// complete reports whether every track of the album's chosen release has a
// file.
func complete(s *lidarr.Statistics) bool {
	want := s.TrackCount
	if want == 0 {
		want = s.TotalTrackCount
	}
	return want > 0 && s.TrackFileCount >= want
}

// CheckStatus reports each album's download and whether its tracks are in.
func (r *Router) CheckStatus(ctx context.Context, req *pluginv1.CheckStatusRequest) (*pluginv1.CheckStatusResponse, error) {
	conns := map[string]*pluginv1.RouterConnection{}
	for _, c := range req.GetConnections() {
		conns[c.GetId()] = c
	}
	resp := &pluginv1.CheckStatusResponse{}
	for _, t := range req.GetTargets() {
		st := &pluginv1.TargetStatus{Quality: t.GetQuality(), ConnectionId: t.GetConnectionId()}
		conn, ok := conns[t.GetConnectionId()]
		id, _ := strconv.Atoi(t.GetExternalId())
		if !ok || id <= 0 {
			st.Status, st.Message = statusFailed, "The Lidarr server for this request is gone."
			st.ExternalStatus = st.Status
			resp.Statuses = append(resp.Statuses, st)
			continue
		}
		client := r.newClient(conn)
		album, err := client.Album(ctx, id)
		if errors.Is(err, lidarr.ErrNotFound) {
			st.Status, st.Message = statusFailed, "The album was removed from Lidarr."
			st.ExternalStatus = st.Status
			resp.Statuses = append(resp.Statuses, st)
			continue
		}
		if err != nil {
			return nil, err // Silo keeps the target and asks again next pass
		}
		queue, err := client.Queue(ctx, id)
		if err != nil {
			return nil, err
		}
		describe(st, album, queue)
		resp.Statuses = append(resp.Statuses, st)
	}
	return resp, nil
}

func describe(st *pluginv1.TargetStatus, album *lidarr.Album, queue []lidarr.QueueItem) {
	switch p := progressOf(queue); {
	case p != nil:
		st.Status, st.Progress = statusDownloading, p
	case album.Statistics != nil && complete(album.Statistics):
		st.Status = statusCompleted
	case !album.Monitored:
		st.Status = statusQueued
		st.Wording = &pluginv1.RequestStatusWording{
			Label:  "Not monitored",
			Detail: "Lidarr isn't looking for it. Monitor the album in Lidarr to resume.",
		}
	default:
		st.Status = statusQueued
	}
	st.ExternalStatus = st.Status
}

// phaseRank orders download phases as the host combines them.
var phaseRank = map[string]int{
	"import_blocked": 6, "stalled": 5, "downloading": 4, "importing": 3, "paused": 2, "queued": 1,
}

// progressOf sums Lidarr's downloads for an album, or nil when none is in
// flight.
func progressOf(items []lidarr.QueueItem) *pluginv1.DownloadProgress {
	p := &pluginv1.DownloadProgress{}
	var latest time.Time
	for _, item := range items {
		phase := phaseOf(item)
		if phase == "" {
			continue
		}
		p.Downloads++
		if phaseRank[phase] > phaseRank[p.Phase] {
			p.Phase = phase
		}
		if item.Size > 0 {
			p.BytesTotal += int64(item.Size)
			p.BytesLeft += int64(min(max(item.SizeLeft, 0), item.Size))
		}
		if eta := item.EstimatedCompletionTime; eta != nil && eta.After(latest) {
			latest = *eta
		}
	}
	if p.Downloads == 0 {
		return nil
	}
	if !latest.IsZero() {
		p.EstimatedCompletion = timestamppb.New(latest)
	}
	return p
}

// phaseOf maps a Lidarr queue item to the host's phases; "" means it is not a
// live download.
func phaseOf(item lidarr.QueueItem) string {
	switch strings.ToLower(item.TrackedDownloadState) {
	case "importblocked", "importfailed":
		return "import_blocked"
	case "importpending", "importing":
		return "importing"
	case "failedpending", "failed":
		return "stalled"
	case "imported", "ignored":
		return ""
	}
	if strings.EqualFold(item.TrackedDownloadStatus, "warning") || strings.EqualFold(item.TrackedDownloadStatus, "error") {
		return "stalled"
	}
	switch strings.ToLower(item.Status) {
	case "queued", "delay", "downloadclientunavailable":
		return "queued"
	case "paused":
		return "paused"
	case "completed":
		return "importing"
	case "warning", "failed":
		return "stalled"
	case "":
		return ""
	}
	return "downloading"
}

// TestConnection checks Lidarr's URL and API key.
func (r *Router) TestConnection(ctx context.Context, req *pluginv1.TestConnectionRequest) (*pluginv1.TestConnectionResponse, error) {
	version, err := r.newClient(req.GetConnection()).Status(ctx)
	switch {
	case err == nil:
		msg := "Connected to Lidarr."
		if version != "" {
			msg = "Connected to Lidarr " + version + "."
		}
		return &pluginv1.TestConnectionResponse{Ok: true, Message: msg}, nil
	case errors.Is(err, lidarr.ErrUnauthorized):
		return &pluginv1.TestConnectionResponse{Message: "Lidarr refused the API key. Copy it from Lidarr's Settings › General."}, nil
	default:
		return &pluginv1.TestConnectionResponse{Message: "Could not reach Lidarr: " + err.Error()}, nil
	}
}

// ListConfigOptions fills the root folder and profile dropdowns. Silo's form
// takes the first option when nothing is chosen, so each list starts with the
// automatic choice.
func (r *Router) ListConfigOptions(ctx context.Context, req *pluginv1.ListConfigOptionsRequest) (*pluginv1.ListConfigOptionsResponse, error) {
	resp := &pluginv1.ListConfigOptionsResponse{OptionsByField: map[string]*pluginv1.ConfigOptionList{}}
	client := r.newClient(req.GetConnection())
	if folders, err := client.RootFolders(ctx); err == nil {
		list := &pluginv1.ConfigOptionList{Options: []*pluginv1.ConfigOption{{Value: "", Label: "First root folder"}}}
		for _, f := range folders {
			label := f.Path
			if f.Name != "" {
				label = f.Name + " (" + f.Path + ")"
			}
			list.Options = append(list.Options, &pluginv1.ConfigOption{Value: f.Path, Label: label})
		}
		resp.OptionsByField[configRootFolder] = list
	}
	profiles := func(field, auto string, load func(context.Context) ([]lidarr.Profile, error)) {
		ps, err := load(ctx)
		if err != nil {
			return
		}
		list := &pluginv1.ConfigOptionList{Options: []*pluginv1.ConfigOption{{Value: "", Label: auto}}}
		for _, p := range ps {
			list.Options = append(list.Options, &pluginv1.ConfigOption{Value: strconv.Itoa(p.ID), Label: p.Name})
		}
		resp.OptionsByField[field] = list
	}
	profiles(configQualityProfile, "Root folder's default", client.QualityProfiles)
	profiles(configMetadataProfile, "Root folder's default", client.MetadataProfiles)
	return resp, nil
}

// Validate has nothing to check: every setting is a choice Lidarr offered.
func (r *Router) Validate(_ context.Context, _ *pluginv1.ValidateRequest) (*pluginv1.ValidateResponse, error) {
	return &pluginv1.ValidateResponse{}, nil
}
