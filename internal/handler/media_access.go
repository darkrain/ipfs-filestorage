package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/borg001/ipfs-filestorage/internal/config"
	"github.com/borg001/ipfs-filestorage/internal/mediagrant"
	"github.com/borg001/ipfs-filestorage/internal/middleware"
	"github.com/borg001/ipfs-filestorage/internal/ttlcache"
)

var errMediaAccessDenied = errors.New("media access denied")

func writeMediaAccessError(w http.ResponseWriter, r *http.Request, err error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if errors.Is(err, mediagrant.ErrExpired) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"code": "MEDIA_GRANT_EXPIRED", "error": "Media grant expired"})
		return
	}
	if errors.Is(err, mediagrant.ErrInvalid) || errors.Is(err, mediagrant.ErrRevoked) {
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "MEDIA_GRANT_DENIED", "error": "Media grant denied"})
		return
	}
	if errors.Is(err, errMediaAccessDenied) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Media access denied"})
		return
	}
	// The error names the policy address (a CID or a link ID, never the
	// viewer's credential) and what went wrong with it: a timeout, a refused
	// connection or the status the policy answered.
	middleware.NoteFailure(r, "media policy: "+err.Error())
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Media access service unavailable"})
}

type mediaDeliveryMode string

const (
	mediaDeliveryOriginal  mediaDeliveryMode = "original"
	mediaDeliveryBlur      mediaDeliveryMode = "blur"
	mediaDeliveryBlurFaces mediaDeliveryMode = "blur_faces"
	// mediaDeliveryDeny is a file placed somewhere and reachable by this
	// viewer through none of those places.
	mediaDeliveryDeny mediaDeliveryMode = "deny"
)

// errMediaForbidden is a refusal by the policy - a placed file reachable
// through none of its places - answered 403 like every other denial.
var errMediaForbidden = errMediaAccessDenied

type mediaAccessResolver struct {
	cidEndpoint  *url.URL
	linkEndpoint *url.URL
	client       *http.Client
	// callerProof proves to the policy that the storage asks: only then does
	// it answer a blurred decision with the locators of the file
	// (theGHub1/docs#152). Nil without media grant keys.
	callerProof func() string
	// decisionCache keeps allowed link decisions for linkCacheTTL and allowed
	// CID decisions for cidCacheTTL; nil (both zero) asks the policy on
	// every request.
	decisionCache *ttlcache.Cache[mediaDeliveryDecision]
	linkCacheTTL  time.Duration
	cidCacheTTL   time.Duration
}

// policyCallerProof seals a proof with the media grant keys and renews it
// well before it expires.
func policyCallerProof(codec *mediagrant.Codec) func() string {
	var mu sync.Mutex
	var value string
	var renewAt time.Time
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if value == "" || !now.Before(renewAt) {
			sealed, err := codec.SealPolicyCaller(now)
			if err != nil {
				return value
			}
			value, renewAt = sealed, now.Add(mediagrant.PolicyCallerTTL/3)
		}
		return value
	}
}

type mediaDeliveryDecision struct {
	Mode          mediaDeliveryMode
	Managed       bool
	SourceCID     string
	SourceIsVideo bool
	PosterCID     string
	// Crop is the part of the picture the link shows - an avatar framed in
	// the gallery - as the policy wrote it; empty shows the picture whole.
	Crop string
}

func newMediaAccessResolver(cfg config.MediaAccessConfig) *mediaAccessResolver {
	cidEndpoint, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || cidEndpoint.Scheme == "" || cidEndpoint.Host == "" {
		return nil
	}
	linkEndpoint := cidEndpoint
	if configured := strings.TrimSpace(cfg.LinkURL); configured != "" {
		linkEndpoint, err = url.Parse(configured)
		if err != nil || linkEndpoint.Scheme == "" || linkEndpoint.Host == "" {
			return nil
		}
	}
	timeout := time.Duration(cfg.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 2500 * time.Millisecond
	}
	// Policy calls reuse their connections. With the standard two idle ones
	// a burst of new sessions dialled the policy (through the local relay
	// and an edge) once per call and closed nearly all of them afterwards.
	idle := cfg.MaxIdleConns
	if idle <= 0 {
		idle = 128
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = idle
	transport.MaxIdleConnsPerHost = idle
	resolver := &mediaAccessResolver{cidEndpoint: cidEndpoint, linkEndpoint: linkEndpoint,
		client: &http.Client{Timeout: timeout, Transport: transport}}
	if cfg.LinkCacheTTL > 0 || cfg.CIDCacheTTL > 0 {
		resolver.decisionCache = ttlcache.New[mediaDeliveryDecision](cfg.LinkCacheMaxEntries)
		resolver.linkCacheTTL = cfg.LinkCacheTTL
		resolver.cidCacheTTL = cfg.CIDCacheTTL
	}
	return resolver
}

// Resolve requires an explicit policy for every resource, including
// attachments: an empty response is a denial, never evidence that a resource
// is public. The policy's answer for a placed file comes back as it is, and
// errMediaForbidden when the viewer may reach none of its places.
//
// A media_link in the query speaks only for its own file. The decision used
// to be taken for the link and applied to whatever CID the path named, so a
// viewer's own public link served the original of any CID he knew - a private
// gallery photo, a hidden face. A link that is not this file's is set aside
// and the file is judged by its CID alone.
func (r *mediaAccessResolver) Resolve(ctx context.Context, source *http.Request, cid string) (mediaDeliveryDecision, error) {
	decision, err := r.resolve(ctx, source, cid, "")
	// Only the link's own file counts: its poster and metadata are written by
	// whoever registered the asset, so they could name anyone's CID.
	if err == nil && cid != "" && source != nil && strings.TrimSpace(source.URL.Query().Get("media_link")) != "" &&
		decision.Managed && decision.SourceCID != cid {
		stripped := source.Clone(ctx)
		query := stripped.URL.Query()
		query.Del("media_link")
		stripped.URL.RawQuery = query.Encode()
		decision, err = r.resolve(ctx, stripped, cid, "")
	}
	if err == nil && decision.Mode == mediaDeliveryDeny {
		return mediaDeliveryDecision{}, errMediaForbidden
	}
	return decision, err
}

// ResolveLink resolves an opaque media_links ID through the internal API.
// The storage server is then the only process that sees the backing CID.
func (r *mediaAccessResolver) ResolveLink(ctx context.Context, source *http.Request, mediaLink string) (mediaDeliveryDecision, error) {
	if strings.TrimSpace(mediaLink) == "" {
		return mediaDeliveryDecision{}, fmt.Errorf("media link is required")
	}
	decision, err := r.resolve(ctx, source, "", mediaLink)
	if err != nil {
		return mediaDeliveryDecision{}, err
	}
	if !decision.Managed || decision.SourceCID == "" {
		return mediaDeliveryDecision{}, errMediaAccessDenied
	}
	return decision, nil
}

func (r *mediaAccessResolver) resolve(ctx context.Context, source *http.Request, cid, requestedMediaLink string) (mediaDeliveryDecision, error) {
	if r == nil {
		return mediaDeliveryDecision{}, fmt.Errorf("media policy is not configured")
	}
	endpoint := *r.cidEndpoint
	query := endpoint.Query()
	mediaLink := requestedMediaLink
	if source != nil && mediaLink == "" {
		mediaLink = strings.TrimSpace(source.URL.Query().Get("media_link"))
	}
	if mediaLink != "" {
		endpoint = *r.linkEndpoint
		// The opaque link is the policy resource. A standard generator view
		// avoids the list action's second COUNT query on every file request.
		endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/view/id/" + url.PathEscape(mediaLink)
		query.Del("search")
		query.Del("size")
		query.Del("media_link")
	} else {
		if cid != "" {
			searchCID := cid
			if source != nil && source.URL.Query().Get("media_root") != "" {
				searchCID = source.URL.Query().Get("media_root")
			}
			query.Set("search", searchCID)
		}
		query.Set("size", "2")
	}
	endpoint.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return mediaDeliveryDecision{}, fmt.Errorf("create media policy request: %w", err)
	}
	forwardMediaAuthorization(req, source)
	if r.callerProof != nil {
		if proof := r.callerProof(); proof != "" {
			req.Header.Set(mediagrant.PolicyCallerHeader, proof)
		}
	}

	ttl := r.cidCacheTTL
	if mediaLink != "" {
		ttl = r.linkCacheTTL
	}
	if ttl > 0 && r.decisionCache != nil {
		return r.decisionCache.Fetch(ctx, decisionKey(req), func(detached context.Context) (mediaDeliveryDecision, time.Duration, error) {
			decision, err := r.ask(req.WithContext(detached))
			if err != nil || decision.Mode == mediaDeliveryDeny {
				return decision, 0, err
			}
			return decision, ttl, nil
		})
	}
	return r.ask(req)
}

// decisionKey names everything the policy's answer depends on in the
// request: the link or the CID (both in the URL, which tells the two routes
// apart), the viewer's credential and whether the storage proved itself (the
// policy then returns the file's locators). The proof's own value rotates and
// is not part of the answer.
func decisionKey(req *http.Request) ttlcache.Key {
	h := sha256.New()
	h.Write([]byte(req.URL.String()))
	h.Write([]byte{0})
	h.Write([]byte(req.Header.Get("Authorization")))
	if req.Header.Get(mediagrant.PolicyCallerHeader) != "" {
		h.Write([]byte{0, 1})
	}
	var key ttlcache.Key
	h.Sum(key[:0])
	return key
}

// ask sends one policy request and reads its decision.
func (r *mediaAccessResolver) ask(req *http.Request) (mediaDeliveryDecision, error) {
	response, err := r.client.Do(req)
	if err != nil {
		return mediaDeliveryDecision{}, fmt.Errorf("request media policy: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusUnauthorized {
		return mediaDeliveryDecision{}, errMediaAccessDenied
	}
	// The current generator View encodes an absent/filtered record as 400.
	// Only this exact domain error is a denial; SQL/transport errors remain 503.
	if response.StatusCode == http.StatusBadRequest {
		var failure struct {
			Message string `json:"message"`
		}
		if json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&failure) == nil && failure.Message == "Record not found" {
			return mediaDeliveryDecision{}, errMediaAccessDenied
		}
	}
	if response.StatusCode != http.StatusOK {
		return mediaDeliveryDecision{}, fmt.Errorf("media policy returned HTTP %d", response.StatusCode)
	}

	var payload struct {
		Rows []map[string]interface{} `json:"rows"`
		Item map[string]interface{}   `json:"item"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return mediaDeliveryDecision{}, fmt.Errorf("decode media policy: %w", err)
	}
	if payload.Item != nil {
		payload.Rows = []map[string]interface{}{payload.Item}
	}
	if len(payload.Rows) == 0 {
		return mediaDeliveryDecision{}, errMediaAccessDenied
	}

	decision := mediaDeliveryDecision{Mode: mediaDeliveryOriginal, Managed: true}
	for _, row := range payload.Rows {
		candidate, ok := responseString(row["delivery_mode"])
		if !ok {
			return mediaDeliveryDecision{}, fmt.Errorf("media policy response has no delivery_mode")
		}
		switch mediaDeliveryMode(candidate) {
		case mediaDeliveryDeny:
			decision.Mode = mediaDeliveryDeny
		case mediaDeliveryBlur:
			if decision.Mode != mediaDeliveryDeny {
				decision.Mode = mediaDeliveryBlur
			}
		case mediaDeliveryBlurFaces:
			if decision.Mode != mediaDeliveryBlur && decision.Mode != mediaDeliveryDeny {
				decision.Mode = mediaDeliveryBlurFaces
			}
		case mediaDeliveryOriginal:
		default:
			return mediaDeliveryDecision{}, fmt.Errorf("media policy returned unsupported mode %q", candidate)
		}
		if decision.SourceCID == "" {
			decision.SourceCID = mediaStorageCID(row["storage_uri"])
			sourceURI, _ := responseString(row["storage_uri"])
			// A master is trusted to name its posters and parts only when the
			// API vouches that the encoder wrote it. The video:// scheme is
			// written by whoever registers the file, and a text file
			// registered as one listed another user's photo as its poster
			// and served it unblurred (theGHub1/docs#152).
			decision.SourceIsVideo = strings.HasPrefix(sourceURI, "video://") && responseBool(row["video_root"])
		}
		if decision.PosterCID == "" {
			decision.PosterCID = mediaStorageCID(row["poster_uri"])
		}
		if decision.Crop == "" {
			if crop, ok := responseString(row["delivery_crop"]); ok {
				if _, valid := parseDeliveryCrop(crop); valid {
					decision.Crop = crop
				}
			}
		}
	}
	return decision, nil
}

func mediaStorageCID(value interface{}) string {
	uri, ok := responseString(value)
	if !ok {
		return ""
	}
	for _, prefix := range []string{"ipfs://", "video://"} {
		if cid := strings.TrimPrefix(uri, prefix); cid != uri {
			return strings.TrimSpace(cid)
		}
	}
	return ""
}

func responseMap(value interface{}) (map[string]interface{}, bool) {
	switch typed := value.(type) {
	case map[string]interface{}:
		if nested, exists := typed["value"]; exists && len(typed) == 1 {
			return responseMap(nested)
		}
		return typed, true
	case string:
		var decoded map[string]interface{}
		if err := json.Unmarshal([]byte(typed), &decoded); err == nil {
			return decoded, true
		}
	}
	return nil, false
}

func responseBool(value interface{}) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case map[string]interface{}:
		return responseBool(typed["value"])
	default:
		return false
	}
}

func responseString(value interface{}) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, typed != ""
	case map[string]interface{}:
		return responseString(typed["value"])
	default:
		return "", false
	}
}

func forwardMediaAuthorization(target *http.Request, source *http.Request) {
	if source == nil {
		return
	}
	if authorization := source.Header.Get("Authorization"); authorization != "" {
		target.Header.Set("Authorization", authorization)
		return
	}
	if token := source.URL.Query().Get("token"); token != "" {
		target.Header.Set("Authorization", "Bearer "+token)
		return
	}
	if token := source.URL.Query().Get("access_token"); token != "" {
		target.Header.Set("Authorization", "Bearer "+token)
	}
}

func (h *Handler) resolveMediaDelivery(r *http.Request, cid string) (mediaDeliveryDecision, error) {
	// Grants never authorize a legacy CID route. It cannot be used to smuggle
	// a child file or a different resource past the immutable link contract.
	if r.URL.Query().Has("grant") {
		return mediaDeliveryDecision{}, mediagrant.ErrInvalid
	}
	if h.mediaAccess == nil {
		if h.cfg != nil && h.cfg.MediaAccess.AllowUnmanaged && h.cfg.MediaAccess.URL == "" && h.cfg.MediaAccess.LinkURL == "" {
			return mediaDeliveryDecision{Mode: mediaDeliveryOriginal}, nil
		}
		return mediaDeliveryDecision{}, fmt.Errorf("media policy is not configured")
	}
	decision, err := h.mediaAccess.Resolve(r.Context(), r, cid)
	if err != nil {
		return mediaDeliveryDecision{}, err
	}
	if decision.Managed {
		if err := h.validateMediaResource(r, cid, decision); err != nil {
			return mediaDeliveryDecision{}, err
		}
	}
	return decision, nil
}

func (h *Handler) resolveMediaDeliveryLink(r *http.Request, mediaLink string) (mediaDeliveryDecision, error) {
	if r.URL.Query().Has("grant") {
		return h.mediaGrants.resolve(r, mediaLink)
	}
	if h.mediaAccess == nil {
		return mediaDeliveryDecision{}, fmt.Errorf("media access resolver is not configured")
	}
	return h.mediaAccess.ResolveLink(r.Context(), r, mediaLink)
}

// MediaDeliveryHeader names what a managed picture's viewer was given:
// "original", or the "blur" / "blur_faces" the policy put in its place. The
// same address can give either, as the viewer's access changes. The web app
// keeps pictures in the browser for a day (webapp perf/media-browser-cache)
// and keeps only those given in full: a picture blurred for want of access
// is asked again, so access bought later shows at once. The CORS middleware
// exposes the header to the page's scripts.
const MediaDeliveryHeader = "X-Media-Delivery"

func setMediaDeliveryHeader(w http.ResponseWriter, decision mediaDeliveryDecision) {
	if decision.Managed && decision.Mode != "" {
		w.Header().Set(MediaDeliveryHeader, string(decision.Mode))
	}
}

// protectedMediaCacheControl keeps every answer out of shared caches: an
// unmanaged file is a chat or support attachment, private to its thread even
// though the policy does not govern it.
func protectedMediaCacheControl(managed bool) string {
	if managed {
		return "private, no-store"
	}
	return "private, max-age=31536000, immutable"
}
