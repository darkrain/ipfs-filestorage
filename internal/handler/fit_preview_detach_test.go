package handler

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/borg001/ipfs-filestorage/internal/config"
	"github.com/borg001/ipfs-filestorage/internal/ipfs"
	"github.com/borg001/ipfs-filestorage/internal/store"
)

// gatedCluster holds reads of one path until gate closes, and fails a read
// whose context ends first, as the IPFS client does.
type gatedCluster struct {
	ipfs.Clusterer
	only    string
	started chan struct{}
	gate    chan struct{}
}

func (g *gatedCluster) ClusterTryFetchPath(ctx context.Context, cid, filePath string) (io.ReadCloser, error) {
	if filePath != g.only {
		return g.Clusterer.ClusterTryFetchPath(ctx, cid, filePath)
	}
	select {
	case g.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-g.gate:
	}
	return g.Clusterer.ClusterTryFetchPath(ctx, cid, filePath)
}

// The first request for a missing preview draws it, the rest wait. The
// drawing used the first request's context: when that viewer left, every
// waiting request got 503 "Configured preview is unavailable".
func TestConfiguredPreviewSurvivesFirstCallerLeaving(t *testing.T) {
	h := setupTestHandler(&config.Config{Image: config.ImageConfig{ProcessingEnabled: true, JPEGQuality: 82}})
	overrides, err := store.NewVariantOverrides(filepath.Join(t.TempDir(), "variants.json"))
	if err != nil {
		t.Fatal(err)
	}
	h.variantOverrides = overrides
	var input bytes.Buffer
	if err := jpeg.Encode(&input, image.NewRGBA(image.Rect(0, 0, 400, 200)), nil); err != nil {
		t.Fatal(err)
	}
	manifest, err := h.buildFileBundle(context.Background(), "photo.jpg", input.Bytes(), "image/jpeg")
	if err != nil {
		t.Fatal(err)
	}
	h.cfg.Image.Variants = []config.ImageVariant{{Key: "fit_480", Width: 480, Height: 480, Mode: "fit"}}
	gated := &gatedCluster{Clusterer: h.cluster, only: manifest.Original.BundlePath, started: make(chan struct{}, 1), gate: make(chan struct{})}
	h.cluster = gated
	path := "/file/" + manifest.CID + "/fit_480"

	leaving, leave := context.WithCancel(context.Background())
	first := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		h.HandleFile(w, httptest.NewRequest(http.MethodGet, path, nil).WithContext(leaving))
		first <- w.Code
	}()
	<-gated.started
	second := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		h.HandleFile(w, httptest.NewRequest(http.MethodGet, path, nil))
		second <- w
	}()
	time.Sleep(50 * time.Millisecond) // the second request joins the drawing
	leave()
	<-first
	close(gated.gate)
	select {
	case w := <-second:
		if w.Code != http.StatusOK {
			t.Fatalf("waiting request got %d %s after the first one left", w.Code, w.Body.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiting request never finished")
	}
}
