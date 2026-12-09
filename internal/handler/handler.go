package handler

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/borg001/ipfs-filestorage/internal/bundle"
	"github.com/borg001/ipfs-filestorage/internal/config"
	"github.com/borg001/ipfs-filestorage/internal/imageproc"
	"github.com/borg001/ipfs-filestorage/internal/ipfs"
	"github.com/borg001/ipfs-filestorage/internal/mediagrant"
	"github.com/borg001/ipfs-filestorage/internal/middleware"
	"github.com/borg001/ipfs-filestorage/internal/store"
	"github.com/borg001/ipfs-filestorage/internal/unpin"
	"golang.org/x/sync/singleflight"
)

// Response — стандартная структура ответа API.
type Response struct {
	CID      string                  `json:"cid"`
	Name     string                  `json:"name"`
	Size     int64                   `json:"size"`
	Pinned   bool                    `json:"pinned"`
	Type     string                  `json:"type,omitempty"`
	Original *bundle.Asset           `json:"original,omitempty"`
	Variants map[string]bundle.Asset `json:"variants,omitempty"`
	// Receipt is the storage's sealed word that this session uploaded the
	// file. The web app hands it to the API, which records the uploader;
	// only the uploader may then attach the file to a chat or a ticket.
	Receipt string `json:"receipt,omitempty"`
}

// Handler содержит HTTP-хендлеры сервиса.
type Handler struct {
	cfg         *config.Config
	cluster     ipfs.Clusterer
	unpinStore  *store.UnpinStore
	unpinWorker *unpin.Worker
	// variantOverrides serves variants drawn again after upload, such as a
	// face mask redrawn with soft edges, in place of the bundled ones.
	variantOverrides *store.VariantOverrides
	imageProcessor   *imageproc.Processor
	mediaAccess      *mediaAccessResolver
	mediaGrants      *mediaGrantVerifier
	uploads          *uploadBudget
	fitPreviewGroup  singleflight.Group
	manifests        *manifestCache
	files            *fileCache
}

// NewHandler создаёт Handler с подключением к IPFS-кластеру.
func NewHandler(cfg *config.Config) *Handler {
	grants, err := newMediaGrantVerifier(cfg.MediaGrants)
	if err != nil {
		panic(fmt.Errorf("media grant initialization: %w", err))
	}
	cluster := ipfs.NewCluster(cfg.IPFS.ClusterNodes)
	if cluster == nil {
		cluster = ipfs.NewCluster([]string{cfg.IPFS.LocalURL})
	}

	unpinStore, err := store.NewUnpinStore(cfg.Unpin.StorePath)
	if err != nil {
		unpinStore, _ = store.NewUnpinStore("/tmp/unpin-store.json")
	}

	// Kept beside the unpin list, on each instance's own data volume.
	variantOverrides, err := store.NewVariantOverrides(filepath.Join(filepath.Dir(cfg.Unpin.StorePath), "variant-overrides.json"))
	if err != nil {
		log.Printf("[STORAGE] variant overrides unavailable: %v", err)
	}
	files, err := newFileCache(filepath.Join(filepath.Dir(cfg.Unpin.StorePath), "file-cache"), cfg.IPFS.FileCacheBytes, cfg.IPFS.FileCacheMaxEntries)
	if err != nil {
		log.Printf("[STORAGE] file cache unavailable: %v", err)
	}

	h := &Handler{
		cfg:              cfg,
		manifests:        newManifestCache(cfg.IPFS.ManifestCacheBytes),
		files:            files,
		cluster:          cluster,
		unpinStore:       unpinStore,
		variantOverrides: variantOverrides,
		imageProcessor:   imageproc.NewProcessor(cfg.Image, cfg.Video.FFmpegPath),
		mediaAccess:      newMediaAccessResolver(cfg.MediaAccess),
		mediaGrants:      grants,
		uploads:          newUploadBudget(cfg.Upload.DailyBytesPerSession),
	}

	if h.mediaAccess != nil && grants != nil && grants.codec != nil {
		h.mediaAccess.callerProof = policyCallerProof(grants.codec)
	}

	// Запускаем TTL worker
	if cfg.Unpin.TTL > 0 {
		h.unpinWorker = unpin.NewWorker(cluster, unpinStore, cfg.Unpin.TTL, cfg.Unpin.GCInterval)
		h.unpinWorker.Start()
	}

	return h
}

// Cluster is the IPFS cluster the handler reads from.
func (h *Handler) Cluster() ipfs.Clusterer { return h.cluster }

func (h *Handler) replicateAsync(cid string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		retryDelay := time.Duration(h.cfg.Pinning.RetryDelayMs) * time.Millisecond
		if err := h.cluster.ClusterReplicate(ctx, cid, h.cfg.Pinning.Retries, retryDelay); err != nil {
			log.Printf("[replication] async replication failed for %s: %v", cid, err)
		}
	}()
}

// countingReader оборачивает io.Reader и считает прочитанные байты.
type countingReader struct {
	r         io.Reader
	bytesRead int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.bytesRead += int64(n)
	return n, err
}

func responseFromManifest(m bundle.Manifest, pinned bool) Response {
	return Response{
		CID:      m.CID,
		Name:     m.Name,
		Size:     m.Size,
		Pinned:   pinned,
		Type:     m.Type,
		Original: &m.Original,
		Variants: m.Variants,
	}
}

func formatFromFilename(filename string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(filename)), ".")
	if ext == "jpg" {
		return "jpeg"
	}
	if ext == "" {
		return "bin"
	}
	return ext
}

func (h *Handler) buildFileBundle(ctx context.Context, filename string, data []byte, contentType string) (bundle.Manifest, error) {
	// The original is served as uploaded, so what a photo says about where it
	// was taken is taken out first.
	data = imageproc.StripMetadata(data)
	manifest := bundle.NewFileManifest(filename, contentType, formatFromFilename(filename), int64(len(data)))
	entries := map[string][]byte{
		bundle.OriginalFilename: data,
	}

	imageResult, err := h.imageProcessor.Process(ctx, data, contentType)
	if err != nil {
		return bundle.Manifest{}, err
	}
	if imageResult.IsImage {
		manifest.Type = "image"
		manifest.Original.Format = imageResult.Format
		manifest.Original.Width = imageResult.Width
		manifest.Original.Height = imageResult.Height
		if len(imageResult.Variants) > 0 {
			manifest.Variants = make(map[string]bundle.Asset, len(imageResult.Variants))
			for _, variant := range imageResult.Variants {
				entries[variant.Filename] = variant.Data
				manifest.Variants[variant.Key] = bundle.Asset{
					BundlePath:  variant.Filename,
					Format:      variant.Format,
					ContentType: variant.ContentType,
					Width:       variant.Width,
					Height:      variant.Height,
					Size:        int64(len(variant.Data)),
				}
			}
		}
	}

	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return bundle.Manifest{}, err
	}
	entries[bundle.ManifestFilename] = manifestJSON
	result, err := h.cluster.ClusterAddDir(ctx, entries)
	if err != nil {
		return bundle.Manifest{}, err
	}
	manifest.Finalize(result.CID)
	return manifest, nil
}

// validateCID checks that a string looks like a valid IPFS CID.
// cidV0Pattern and cidV1Pattern accept a CID and nothing after it. Checking
// only the prefix and the length let "Qm…/original" through as a CID: the
// access check did not know such a CID and allowed it, and the cluster read
// the original file out of a private photo's bundle.
var (
	cidV0Pattern = regexp.MustCompile(`^Qm[A-Za-z0-9]{44}$`)
	cidV1Pattern = regexp.MustCompile(`^baf[a-z0-9]{50,}$`)
)

func validateCID(cid string) error {
	if cid == "" {
		return fmt.Errorf("CID required")
	}
	if cidV0Pattern.MatchString(cid) || cidV1Pattern.MatchString(cid) {
		return nil
	}
	return fmt.Errorf("invalid CID format")
}

// checkDiskSpace verifies there is enough free disk space for an operation.
// Returns error with HTTP 507 if insufficient.
func checkDiskSpace(dir string, requiredBytes int64) error {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		// If we can't check, allow the operation (best effort)
		return nil
	}
	freeBytes := int64(stat.Bavail) * int64(stat.Bsize)
	if freeBytes < requiredBytes {
		return fmt.Errorf("insufficient disk space: need %d bytes, %d available", requiredBytes, freeBytes)
	}
	return nil
}

// HandleUpload обрабатывает POST /upload (один файл).
func (h *Handler) HandleUpload(w http.ResponseWriter, r *http.Request) {
	if !h.parseUploadForm(w, r, 0) {
		return
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("file")
	if err != nil {
		writeUploadError(w, r, http.StatusBadRequest, "upload_missing_file", nil)
		return
	}
	defer file.Close()

	// Валидация типа
	if err := validateFile(header.Filename, header.Header.Get("Content-Type"), h.cfg); err != nil &&
		!(middleware.IsAPIKey(r.Context()) && validateServiceFile(header.Filename, header.Header.Get("Content-Type"), h.cfg) == nil) {
		writeUploadError(w, r, http.StatusBadRequest, "unsupported_file_type", map[string]any{
			"allowed_extensions": h.cfg.Upload.AllowedExtensions,
		})
		return
	}

	limitedReader := &countingReader{r: io.LimitReader(file, h.cfg.Upload.MaxFileSize+1)}
	data, err := io.ReadAll(limitedReader)
	if err != nil {
		writeUploadError(w, r, http.StatusInternalServerError, "upload_failed", nil)
		return
	}

	// Серверная проверка: если прочитано больше MaxFileSize — файл слишком большой.
	// Это достоверная проверка, основанная на реальных байтах, а не на заголовке.
	if limitedReader.bytesRead > h.cfg.Upload.MaxFileSize {
		writeUploadError(w, r, http.StatusRequestEntityTooLarge, "file_too_large", map[string]any{
			"max_bytes": h.cfg.Upload.MaxFileSize,
		})
		return
	}
	if !h.uploads.allow(r, limitedReader.bytesRead) {
		writeUploadError(w, r, http.StatusTooManyRequests, "upload_quota_exceeded", nil)
		return
	}

	ctx := r.Context()
	contentType := http.DetectContentType(data)
	filename := header.Filename
	if imageproc.IsHEIF(data) {
		converted, convertErr := h.imageProcessor.TranscodeHEIF(ctx, data)
		if convertErr != nil {
			writeUploadError(w, r, http.StatusBadRequest, "unsupported_file_type", map[string]any{
				"allowed_extensions": h.cfg.Upload.AllowedExtensions,
			})
			return
		}
		data = converted
		filename = imageproc.JPEGFilename(filename)
		contentType = "image/jpeg"
	}
	manifest, err := h.buildFileBundle(ctx, filename, data, contentType)
	if err != nil {
		log.Printf("[UPLOAD] build bundle failed: %v", err)
		writeUploadError(w, r, http.StatusInternalServerError, "upload_failed", nil)
		return
	}

	h.replicateAsync(manifest.CID)
	response := responseFromManifest(manifest, true)
	response.Receipt = h.uploadReceipt(r, "file", manifest.CID, nil)
	writeJSON(w, http.StatusOK, response)
}

// uploadReceipt seals what this upload produced for the session that sent
// it, or nothing when grants are off or the uploader is a service key.
func (h *Handler) uploadReceipt(r *http.Request, kind, cid string, children []string) string {
	if h.mediaGrants == nil || h.mediaGrants.codec == nil {
		return ""
	}
	token := middleware.SessionToken(r.Context())
	if token == "" {
		if scheme, value, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " "); ok && strings.EqualFold(scheme, "Bearer") {
			token = strings.TrimSpace(value)
		}
	}
	if token == "" {
		return ""
	}
	receipt, err := h.mediaGrants.codec.SealReceipt(token, kind, cid, children, time.Now())
	if err != nil {
		log.Printf("[UPLOAD] receipt for %s: %v", cid, err)
		return ""
	}
	return receipt
}

// maxFilesPerUpload bounds one multi-file upload.
const maxFilesPerUpload = 20

// HandleUploadMultiple обрабатывает POST /upload-multiple.
func (h *Handler) HandleUploadMultiple(w http.ResponseWriter, r *http.Request) {
	// One request carries at most maxFilesPerUpload files of the allowed size:
	// the body was unbounded and every file got a goroutine of its own.
	var routeLimit int64
	if h.cfg != nil && h.cfg.Upload.MaxFileSize > 0 {
		routeLimit = h.cfg.Upload.MaxFileSize*maxFilesPerUpload + (1 << 20)
	}
	if !h.parseUploadForm(w, r, routeLimit) {
		return
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		writeUploadError(w, r, http.StatusBadRequest, "upload_missing_file", nil)
		return
	}
	if len(files) > maxFilesPerUpload {
		writeUploadError(w, r, http.StatusBadRequest, "upload_form_invalid", nil)
		return
	}
	var batchBytes int64
	for _, fh := range files {
		batchBytes += fh.Size
	}
	if !h.uploads.allow(r, batchBytes) {
		writeUploadError(w, r, http.StatusTooManyRequests, "upload_quota_exceeded", nil)
		return
	}

	// Валидация типов
	invalid := make([]string, 0)
	for _, fh := range files {
		if err := validateFile(fh.Filename, fh.Header.Get("Content-Type"), h.cfg); err != nil {
			invalid = append(invalid, fh.Filename)
		}
	}
	if len(invalid) > 0 {
		writeUploadError(w, r, http.StatusBadRequest, "unsupported_file_type", map[string]any{
			"allowed_extensions": h.cfg.Upload.AllowedExtensions,
			"invalid_files":      invalid,
		})
		return
	}

	// Параллельная загрузка
	ctx := r.Context()
	results := make([]Response, len(files))
	var wg sync.WaitGroup
	var mu sync.Mutex
	type uploadFailure struct {
		code     string
		filename string
	}
	failures := make([]uploadFailure, 0)

	for i, fh := range files {
		wg.Add(1)
		go func(idx int, fileHeader *multipart.FileHeader) {
			defer wg.Done()
			f, err := fileHeader.Open()
			if err != nil {
				mu.Lock()
				failures = append(failures, uploadFailure{code: "upload_failed", filename: fileHeader.Filename})
				mu.Unlock()
				return
			}
			defer f.Close()

			limitedReader := &countingReader{r: io.LimitReader(f, h.cfg.Upload.MaxFileSize+1)}
			data, err := io.ReadAll(limitedReader)
			if err != nil {
				mu.Lock()
				failures = append(failures, uploadFailure{code: "upload_failed", filename: fileHeader.Filename})
				mu.Unlock()
				return
			}

			if limitedReader.bytesRead > h.cfg.Upload.MaxFileSize {
				mu.Lock()
				failures = append(failures, uploadFailure{code: "file_too_large", filename: fileHeader.Filename})
				mu.Unlock()
				return
			}

			contentType := http.DetectContentType(data)
			filename := fileHeader.Filename
			if imageproc.IsHEIF(data) {
				converted, convertErr := h.imageProcessor.TranscodeHEIF(ctx, data)
				if convertErr != nil {
					mu.Lock()
					failures = append(failures, uploadFailure{code: "unsupported_file_type", filename: fileHeader.Filename})
					mu.Unlock()
					return
				}
				data = converted
				filename = imageproc.JPEGFilename(filename)
				contentType = "image/jpeg"
			}
			manifest, err := h.buildFileBundle(ctx, filename, data, contentType)
			if err != nil {
				mu.Lock()
				failures = append(failures, uploadFailure{code: "upload_failed", filename: fileHeader.Filename})
				mu.Unlock()
				return
			}
			h.replicateAsync(manifest.CID)

			response := responseFromManifest(manifest, true)
			response.Receipt = h.uploadReceipt(r, "file", manifest.CID, nil)
			mu.Lock()
			results[idx] = response
			mu.Unlock()
		}(i, fh)
	}
	wg.Wait()

	if len(failures) > 0 {
		code := "upload_failed"
		status := http.StatusInternalServerError
		failedFiles := make([]string, 0, len(failures))
		for _, failure := range failures {
			failedFiles = append(failedFiles, failure.filename)
			if failure.code == "file_too_large" {
				code = failure.code
				status = http.StatusRequestEntityTooLarge
			}
		}
		details := map[string]any{"failed_files": failedFiles}
		if code == "file_too_large" {
			details["max_bytes"] = h.cfg.Upload.MaxFileSize
		}
		writeUploadError(w, r, status, code, details)
		return
	}

	writeJSON(w, http.StatusOK, results)
}

func (h *Handler) readManifest(ctx context.Context, cid string) (bundle.Manifest, error) {
	return h.manifests.load(ctx, cid, func(ctx context.Context) (bundle.Manifest, error) { return h.fetchManifest(ctx, cid) })
}

func (h *Handler) fetchManifest(ctx context.Context, cid string) (bundle.Manifest, error) {
	reader, err := h.cluster.ClusterTryFetchPath(ctx, cid, bundle.ManifestFilename)
	if err != nil {
		return bundle.Manifest{}, err
	}
	defer reader.Close()
	var manifest bundle.Manifest
	if err := json.NewDecoder(reader).Decode(&manifest); err != nil {
		return bundle.Manifest{}, err
	}
	// Decode can stop before the last HTTP chunk/trailers. Closing Kubo's
	// reader then cancels the stream and discards an otherwise reusable TCP
	// connection. Consume EOF, including any IPFS trailer error, first.
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return bundle.Manifest{}, err
	}
	manifest.Finalize(cid)
	return manifest, nil
}

// HandleFile serves legacy CID-addressed file URLs. New browser-facing callers
// use HandleFileLink so a protected asset CID never reaches the DOM.
func (h *Handler) HandleFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/file/"), "/")
	parts := strings.Split(path, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "CID required"})
		return
	}
	cid := parts[0]
	if err := validateCID(cid); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Проверяем unpin-список (soft-delete)
	if h.unpinStore.Has(cid) {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error":   "File not found",
			"message": "File was deleted",
		})
		return
	}

	decision, err := h.resolveMediaDelivery(r, cid)
	if err != nil {
		writeMediaAccessError(w, r, err)
		return
	}
	h.serveFile(w, r, cid, parts[1:], decision)
}

// HandleFileLink serves GET /file/link/{media_link}/{size}. The link ID is
// opaque to the browser; file storage resolves its asset and policy internally.
func (h *Handler) HandleFileLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/file/link/"), "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Media link required"})
		return
	}
	decision, err := h.resolveMediaDeliveryLink(r, parts[0])
	if err != nil {
		writeMediaAccessError(w, r, err)
		return
	}
	if err := validateCID(decision.SourceCID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "File not found"})
		return
	}
	if h.unpinStore.Has(decision.SourceCID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "File not found", "message": "File was deleted"})
		return
	}
	h.serveFile(w, r, decision.SourceCID, parts[1:], decision)
}

func (h *Handler) serveFile(w http.ResponseWriter, r *http.Request, cid string, parts []string, decision mediaDeliveryDecision) {
	ctx := r.Context()
	setMediaDeliveryHeader(w, decision)

	manifest, err := h.readManifest(ctx, cid)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "File not found"})
		return
	}

	if len(parts) == 1 && parts[0] == "bundle" {
		if decision.Managed && decision.Mode != mediaDeliveryOriginal {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Protected media bundle is unavailable"})
			return
		}
		w.Header().Set("Cache-Control", protectedMediaCacheControl(decision.Managed))
		writeJSON(w, http.StatusOK, manifest)
		return
	}

	bundlePath := manifest.Original.BundlePath
	contentType := manifest.Original.ContentType
	variantKey := ""
	if len(parts) == 1 && parts[0] != "" {
		variantKey = parts[0]
	}
	// An explicit masked source may be requested at a bounded size. Keep the
	// policy's stronger mask even when the URL asks for a weaker one.
	requestedMask := ""
	if len(parts) == 2 {
		if _, ok := h.configuredPreview(parts[0]); !ok || (parts[1] != config.PrivacyBlurVariantKey && parts[1] != config.PrivacyFaceBlurVariantKey) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "File not found"})
			return
		}
		variantKey = parts[0]
		requestedMask = parts[1]
	} else if len(parts) > 2 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "File not found"})
		return
	}
	// An avatar shows only the part of its picture it was framed to: each
	// size of it is cut from that part, and a size that is not a configured
	// one - the original - is that part bounded like the whole fit preview.
	crop, cropped := parseDeliveryCrop(decision.Crop)
	if cropped && manifest.Type == "image" {
		if _, configured := h.configuredPreview(variantKey); !configured {
			variantKey = cropFallbackVariant
		}
		if _, configured := h.configuredPreview(variantKey); !configured {
			cropped = false
		}
	} else {
		cropped = false
	}
	if !cropped {
		crop = nil
	}
	if _, configured := h.configuredPreview(variantKey); configured {
		sourceVariant := requestedMask
		if decision.Managed && decision.Mode != mediaDeliveryOriginal {
			if decision.Mode == mediaDeliveryBlur || sourceVariant != config.PrivacyBlurVariantKey {
				sourceVariant = string(decision.Mode)
			}
		}
		// Новые загрузки уже содержат настроенный размер в bundle.
		// Для старых фото и приватных масок вариант создаётся при запросе.
		_, ready := manifest.Variants[variantKey]
		if sourceVariant != "" || !ready || cropped {
			previewCID, err := h.ensureConfiguredPreview(ctx, cid, manifest, variantKey, sourceVariant, crop)
			if err != nil {
				middleware.NoteFailure(r, "configured preview "+variantKey+": "+err.Error())
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Configured preview is unavailable"})
				return
			}
			reader, err := h.readFile(ctx, previewCID, "")
			if err != nil {
				middleware.NoteFailure(r, "read configured preview "+variantKey+": "+err.Error())
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Configured preview is unavailable"})
				return
			}
			defer reader.Close()
			w.Header().Set("Content-Type", "image/jpeg")
			setUserFileHeaders(w, "image/jpeg")
			w.Header().Set("Cache-Control", protectedMediaCacheControl(decision.Managed))
			setCachedFileLength(w, reader)
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodHead {
				return
			}
			copyCachedFile(w, reader)
			return
		}
	}
	if decision.Managed && decision.Mode != mediaDeliveryOriginal {
		variantKey = string(decision.Mode)
	}
	replacement := ""
	if variantKey != "" {
		variant, ok := manifest.Variants[variantKey]
		if !ok {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Protected media variant is unavailable"})
			return
		}
		bundlePath = variant.BundlePath
		contentType = variant.ContentType
		replacement, _ = h.variantOverrides.Get(store.VariantOverrideKey(cid, variantKey))
	} else if len(parts) > 1 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "File not found"})
		return
	}

	// A variant drawn again after upload is served in place of the bundled
	// one; if its file cannot be read, the bundled one still can.
	var reader io.ReadCloser
	if replacement != "" {
		reader, err = h.readFile(ctx, replacement, "")
	}
	if replacement == "" || err != nil {
		reader, err = h.readFile(ctx, cid, bundlePath)
	}
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "File not found"})
		return
	}
	defer reader.Close()

	var source io.Reader = reader
	if contentType == "" {
		buffered := bufio.NewReader(reader)
		source = buffered
		sniff, err := buffered.Peek(512)
		if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
			middleware.NoteFailure(r, "read file: "+err.Error())
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Failed to read file"})
			return
		}
		contentType = http.DetectContentType(sniff)
	}

	w.Header().Set("Content-Type", contentType)
	setUserFileHeaders(w, contentType)
	nameDownload(w, r.URL.Query().Get("name"))
	w.Header().Set("Cache-Control", protectedMediaCacheControl(decision.Managed))
	setCachedFileLength(w, reader)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	copyCachedFile(w, source)
}

// setUserFileHeaders keeps a file anyone uploaded from acting as a page of
// the app. Storage is served from the app's own origin, and an uploaded HTML
// or SVG file ran its script there, next to the session token. No script runs
// in any stored file, and only pictures, video and sound open in place;
// everything else is downloaded.
func setUserFileHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !inlineSafeContentType(contentType) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
	}
}

// nameDownload gives a downloaded file the name it was uploaded with, asked
// for as ?name= (a partner's case.pdf, not its CID; theGHub1/docs#308). It
// only names a download: a picture or a video that opens in place stays as it
// is, and the name is cut to a plain base name. A named text file (a csv is
// stored as text/plain) is a document, so it downloads too instead of opening
// as text in a tab.
func nameDownload(w http.ResponseWriter, name string) {
	disposition := w.Header().Get("Content-Disposition")
	textFile := disposition == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(w.Header().Get("Content-Type"))), "text/plain")
	if disposition != "attachment" && !textFile {
		return
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '"' {
			return -1
		}
		return r
	}, filepath.Base(strings.ReplaceAll(name, "\\", "/")))
	name = strings.TrimSpace(name)
	if runes := []rune(name); len(runes) > 120 {
		name = string(runes[:120])
	}
	if name == "" || name == "." || name == ".." {
		return
	}
	if value := mime.FormatMediaType("attachment", map[string]string{"filename": name}); value != "" {
		w.Header().Set("Content-Disposition", value)
	}
}

func inlineSafeContentType(contentType string) bool {
	mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch mediaType {
	case "image/jpeg", "image/png", "image/webp", "image/gif", "image/avif", "image/heic", "image/heif", "text/plain":
		return true
	}
	return strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/") || mediaType == "application/vnd.apple.mpegurl"
}

// HandleDelete обрабатывает DELETE /file/{cid}.
func (h *Handler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	// Files are taken down by the platform, never by a signed-in person: any
	// session could unpin any CID it had seen, and CIDs travel in every page.
	if middleware.UserIDFromContext(r.Context()) != "api-key" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Deleting files is not allowed"})
		return
	}
	cid := strings.TrimPrefix(r.URL.Path, "/file/")
	if err := validateCID(cid); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if h.mediaGrants != nil {
		err := h.mediaGrants.state.Revoke(r.Context(), mediagrant.FileResource(cid))
		if err != nil {
			writeMediaAccessError(w, r, err)
			return
		}
	}

	// Добавляем в unpin-список (soft-delete)
	cidsToUnpin := []string{cid}
	if group := h.unpinStore.GetGroup(cid); len(group) > 0 {
		h.unpinStore.AddGroup(cid, group)
		cidsToUnpin = group
	} else {
		h.unpinStore.Add(cid)
	}

	// Асинхронный unpin на всех нодах — используем detached context
	// (request context отменяется когда клиент закрывает соединение)
	go func() {
		unpinCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, unpinCID := range cidsToUnpin {
			h.cluster.ClusterUnpinAll(unpinCtx, unpinCID)
		}
	}()

	writeJSON(w, http.StatusOK, map[string]string{
		"status": "deleted",
		"cid":    cid,
	})
}

func (h *Handler) readFile(ctx context.Context, cid, path string) (io.ReadCloser, error) {
	return h.files.open(ctx, cid+"/"+path, func() (io.ReadCloser, error) {
		if path == "" {
			return h.cluster.ClusterTryFetch(ctx, cid)
		}
		return h.cluster.ClusterTryFetchPath(ctx, cid, path)
	})
}
