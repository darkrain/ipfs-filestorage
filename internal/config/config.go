package config

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Config holds all configuration for the service.
type Config struct {
	Server      ServerConfig
	IPFS        IPFSConfig
	API         APIConfig
	Upload      UploadConfig
	Image       ImageConfig
	Pinning     PinningConfig
	Unpin       UnpinConfig
	CORS        CORSConfig
	Video       VideoConfig
	Auth        AuthConfig
	MediaAccess MediaAccessConfig
	MediaGrants MediaGrantConfig
	RateLimit   RateLimitConfig
	PublicMedia PublicMediaConfig
}

// PublicMediaConfig configures public media packages (internal/publicmedia):
// films for the platform's own sites, served without an account. Off while
// PUBLIC_MEDIA_PACKAGES is empty.
type PublicMediaConfig struct {
	// Packages maps a name to a directory CID: PUBLIC_MEDIA_PACKAGES=first=bafy…,model=bafy…
	Packages map[string]string
	// Origins are the sites allowed to play them (PUBLIC_MEDIA_ORIGINS).
	Origins []string
	// LinkTTL is the life of a signed link (PUBLIC_MEDIA_LINK_TTL, 45m).
	LinkTTL time.Duration
	// SigningKey signs the links (PUBLIC_MEDIA_SIGNING_KEY, base64 of >= 32 bytes).
	SigningKey string
	// AllowNoOrigin accepts requests naming no site: Safari's native HLS
	// player (PUBLIC_MEDIA_ALLOW_NO_ORIGIN, true).
	AllowNoOrigin bool
	// Its own per-client limit, apart from the authenticated routes'.
	RateLimit RateLimitConfig
}

type ServerConfig struct {
	Port string
}

type MediaGrantConfig struct {
	Enabled                                        bool
	ActiveKey, Audience, Keys, RedisURL, Namespace string
	// QueryTokens accepts a raw session token in ?token= / ?access_token=
	// (MEDIA_QUERY_TOKENS). Off: media addresses carry a sealed, one-hour
	// media session instead of the account session (theGHub1/docs#154).
	QueryTokens bool
}

type IPFSConfig struct {
	// URL локальной IPFS-ноды (с которой работает этот инстанс)
	LocalURL string
	// URLs всех нод кластера (включая локальную) для репликации
	ClusterNodes []string
	// Budget for decoded immutable bundle manifests; zero disables caching.
	ManifestCacheBytes int
	// Disposable disk cache of completed immutable file reads; zero disables it.
	FileCacheBytes int64
	// FileCacheMaxEntries caps the files in that cache (default 4096).
	FileCacheMaxEntries int
}

type APIConfig struct {
	Keys []string
}

// DefaultUploadExtensions are the files the app's upload fields accept.
var DefaultUploadExtensions = []string{"png", "jpg", "jpeg", "webp", "heic", "heif", "pdf", "txt", "mp4", "mov", "webm", "avi", "mkv"}

type UploadConfig struct {
	MaxFileSize int64
	// MaxRequestSize bounds the entire multipart body on every upload route.
	// Zero preserves the legacy per-route limits.
	MaxRequestSize int64
	// DailyBytesPerSession bounds what one session uploads a day on one
	// instance; 0 turns the bound off.
	DailyBytesPerSession int64
	AllowedExtensions    []string
	AllowedMimeTypes     map[string]bool
	// ServiceExtensions are taken from the platform's API key only, never
	// from a user's session: the attachments of a partner's application -
	// spreadsheets - which the API uploads for a visitor without an account
	// and lets only the administrators read (theGHub1/docs#308).
	ServiceExtensions []string
}

// DefaultServiceUploadExtensions are the files only the API's key uploads.
var DefaultServiceUploadExtensions = []string{"xlsx", "csv"}

// ServiceUploadMimeTypes are the types the service extensions come with.
var ServiceUploadMimeTypes = map[string]bool{
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": true,
	"text/csv":                 true,
	"text/csv; charset=utf-8":  true,
	"application/octet-stream": true,
}

type ImageVariant struct {
	Key    string `json:"key"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Mode   string `json:"mode,omitempty"`
}

const (
	// PrivacyBlurVariantKey is the full-image blur variant. It is safe to use
	// as a restricted-media preview only when the original URL is not exposed.
	PrivacyBlurVariantKey = "blur"
	// PrivacyFaceBlurVariantKey masks detected faces while preserving the rest
	// of the image for contexts where the full image remains visible.
	PrivacyFaceBlurVariantKey = "blur_faces"
)

type ImagePrivacyConfig struct {
	// BlurRadius is the radius used for the whole-image restricted preview.
	BlurRadius int
	// FaceBlurRadius is the minimum radius used for every detected face.
	FaceBlurRadius int
	// FaceDetectionMaxDimension bounds detector work by downscaling the input.
	FaceDetectionMaxDimension int
	// FaceDetectionScoreThreshold rejects low-confidence YuNet detections.
	FaceDetectionScoreThreshold float64
	// FaceDetectionNMSThreshold controls YuNet non-maximum suppression.
	FaceDetectionNMSThreshold float64
	// WorkingPixels bounds the copy of an upload that privacy variants and
	// sizes are made from (IMAGE_WORKING_PIXELS); a larger picture is scaled
	// down first instead of being blurred at full size.
	WorkingPixels int
}

func DefaultImagePrivacyConfig() ImagePrivacyConfig {
	return ImagePrivacyConfig{
		BlurRadius:                  24,
		FaceBlurRadius:              16,
		FaceDetectionMaxDimension:   1280,
		FaceDetectionScoreThreshold: 0.8,
		FaceDetectionNMSThreshold:   0.3,
		WorkingPixels:               12_000_000,
	}
}

// NormalizeImagePrivacyConfig gives programmatic configs the same safe defaults
// as environment-based configuration.
func NormalizeImagePrivacyConfig(value ImagePrivacyConfig) ImagePrivacyConfig {
	defaults := DefaultImagePrivacyConfig()
	if value.BlurRadius <= 0 {
		value.BlurRadius = defaults.BlurRadius
	}
	if value.FaceBlurRadius <= 0 {
		value.FaceBlurRadius = defaults.FaceBlurRadius
	}
	if value.FaceDetectionMaxDimension <= 0 {
		value.FaceDetectionMaxDimension = defaults.FaceDetectionMaxDimension
	}
	if value.FaceDetectionScoreThreshold <= 0 {
		value.FaceDetectionScoreThreshold = defaults.FaceDetectionScoreThreshold
	}
	if value.FaceDetectionNMSThreshold <= 0 {
		value.FaceDetectionNMSThreshold = defaults.FaceDetectionNMSThreshold
	}
	if value.WorkingPixels <= 0 {
		value.WorkingPixels = defaults.WorkingPixels
	}
	value.FaceDetectionScoreThreshold = clampFloat(value.FaceDetectionScoreThreshold, 0.1, 0.99)
	value.FaceDetectionNMSThreshold = clampFloat(value.FaceDetectionNMSThreshold, 0.1, 0.99)
	return value
}

type ImageConfig struct {
	ProcessingEnabled bool
	Variants          []ImageVariant
	OutputFormat      string
	JPEGProgressive   bool
	JPEGQuality       int
	WebPQuality       int
	ResizePolicy      string
	Privacy           ImagePrivacyConfig
	// ProcessSlots is how many pictures one process works on at once
	// (IMAGE_PROCESS_SLOTS), across every upload route.
	ProcessSlots int
}

type PinningConfig struct {
	Retries      int
	RetryDelayMs int
}

type UnpinConfig struct {
	// TTL после которого GC физически анпиннит файл из unpin-списка
	TTL time.Duration
	// Интервал запуска GC-воркера
	GCInterval time.Duration
	// Путь к JSON-файлу для персистентности unpin-списка
	StorePath string
}

type CORSConfig struct {
	AllowedOrigins []string
	AllowedHeaders []string
}

// VideoConfig — настройки видеопроцессинга и стриминга.
type VideoConfig struct {
	// Макс. длительность видео (сек)
	MaxDurationSec int
	// Макс. размер исходного файла (байт)
	MaxSizeBytes int64
	// Допустимое отклонение от пропорции 9:16
	// Длительность одного чанка (сек)
	SegmentDurationSec int
	// MaxLongSide is the longest frame side accepted (VIDEO_MAX_LONG_SIDE,
	// 1280): the browser compresses a video to 720p before it is uploaded.
	MaxLongSide int
	// Путь к бинарнику ffmpeg
	FFmpegPath string
	// Путь к бинарнику ffprobe
	FFprobePath string
	// Временная директория для обработки
	TempDir string
	// Размеры JPEG-превью, которые генерируются для видео.
	ThumbnailVariants []ImageVariant
	// Время кадра для превью (сек)
	ThumbnailTimeSec float64
	// JPEG qscale для ffmpeg (1 лучше, 31 хуже)
	ThumbnailQScale int
}

// AuthConfig — настройки аутентификации.
type AuthConfig struct {
	// LuaScript is the path to .lua file (empty = disabled).
	LuaScript string
	// LuaTimeoutMs is the max execution time in milliseconds.
	LuaTimeoutMs int
	// LuaEnvWhitelist is a comma-separated list of env var names accessible via env.get().
	LuaEnvWhitelist string
	// LuaMaxMemoryMB is the max VM memory in megabytes.
	LuaMaxMemoryMB int
	// HTTPCacheTTL keeps 2xx answers to the script's GET calls (0 = off).
	HTTPCacheTTL time.Duration
	// HTTPCacheNegativeTTL keeps 401/403 answers (0 = not cached).
	HTTPCacheNegativeTTL time.Duration
	// HTTPCacheMaxEntries bounds the cache (least recently used goes first).
	HTTPCacheMaxEntries int
	// LuaPoolSize is how many prepared Lua states wait between requests;
	// 0 builds a new one per request. Default: GOMAXPROCS*4.
	LuaPoolSize int
}

// MediaAccessConfig points to authenticated generator resources that decide
// which rendition of media a caller may receive.
type MediaAccessConfig struct {
	// AllowUnmanaged explicitly selects a storage deployment without media ACLs.
	AllowUnmanaged bool
	// URL resolves legacy CID requests through the bounded list policy resource.
	URL string
	// LinkURL resolves opaque /file/link/{id} requests. An empty value falls
	// back to URL for single-endpoint deployments.
	LinkURL   string
	TimeoutMs int
	// LinkCacheTTL keeps an allowed answer for a link, a credential and the
	// storage's caller proof (0 = off). Refusals and errors are never kept.
	LinkCacheTTL time.Duration
	// LinkCacheMaxEntries bounds that cache (least recently used goes first).
	// Link and CID decisions share it.
	LinkCacheMaxEntries int
	// CIDCacheTTL keeps an allowed answer of the legacy CID route the same
	// way, for a CID (or media_root) and a credential (0 = off).
	CIDCacheTTL time.Duration
	// MaxIdleConns is how many open connections to the policy are kept for
	// reuse. The standard client kept two, so a burst of requests opened a
	// new connection for nearly every policy call.
	MaxIdleConns int
}

// RateLimitConfig — настройки rate limiting.
type RateLimitConfig struct {
	RPS   float64
	Burst int
}

// Load читает конфигурацию из переменных окружения.
func Load() *Config {
	corsOrigins := getEnvSlice("CORS_ALLOWED_ORIGINS", []string{})
	if len(corsOrigins) == 0 {
		fmt.Fprintln(os.Stderr, "[WARN] CORS_ALLOWED_ORIGINS is empty — no CORS headers will be set. Set explicit origins for production.")
	}

	return &Config{
		Server: ServerConfig{
			Port: getEnv("SERVER_PORT", "3000"),
		},
		IPFS: IPFSConfig{
			LocalURL:            getEnv("IPFS_URL", "http://localhost:5001"),
			ClusterNodes:        getEnvSlice("CLUSTER_NODES", []string{"http://localhost:5001"}),
			ManifestCacheBytes:  getEnvInt("IPFS_MANIFEST_CACHE_BYTES", 8<<20),
			FileCacheBytes:      int64(getEnvInt("IPFS_FILE_CACHE_BYTES", 0)),
			FileCacheMaxEntries: getEnvInt("IPFS_FILE_CACHE_MAX_ENTRIES", 4096),
		},
		API: APIConfig{
			Keys: getEnvSlice("API_KEYS", []string{}),
		},
		// No HTML or SVG: storage is served from the app's origin, and such a
		// file runs script there. Only what the app's upload fields accept is
		// taken (theGHub1/docs#152): pictures and video everywhere, pdf in
		// chat and support, plain text in support. json, doc, docx and zip
		// were accepted by no field and let anyone keep arbitrary files here.
		Upload: UploadConfig{
			MaxFileSize:          getEnvInt64("UPLOAD_MAX_FILE_SIZE", 10*1024*1024),
			MaxRequestSize:       getEnvInt64("UPLOAD_MAX_REQUEST_SIZE", 0),
			DailyBytesPerSession: getEnvInt64("UPLOAD_DAILY_BYTES_PER_SESSION", 4*1024*1024*1024),
			AllowedExtensions:    getEnvSlice("UPLOAD_ALLOWED_EXTENSIONS", DefaultUploadExtensions),
			ServiceExtensions:    getEnvSlice("UPLOAD_SERVICE_EXTENSIONS", DefaultServiceUploadExtensions),
			AllowedMimeTypes: map[string]bool{
				"image/png":  true,
				"image/jpeg": true,
				"image/webp": true,
				// A phone shooting in "High Efficiency" uploads HEIC. It is
				// converted to JPEG at ingest, so nothing downstream has to
				// know the format.
				"image/heic":                true,
				"image/heif":                true,
				"image/heic-sequence":       true,
				"image/heif-sequence":       true,
				"application/pdf":           true,
				"application/octet-stream":  true,
				"text/plain":                true,
				"text/plain; charset=utf-8": true,
				"video/mp4":                 true,
				"video/quicktime":           true,
				"video/webm":                true,
				"video/x-msvideo":           true,
				"video/x-matroska":          true,
			},
		},
		Image: ImageConfig{
			ProcessingEnabled: getEnvBool("IMAGE_PROCESSING_ENABLED", true),
			Variants: getEnvImageVariants("IMAGE_VARIANTS", []ImageVariant{
				{Key: "100x100", Width: 100, Height: 100},
				{Key: "320x320", Width: 320, Height: 320},
				{Key: "480x640", Width: 480, Height: 640},
				{Key: "640x640", Width: 640, Height: 640},
				{Key: "768x1024", Width: 768, Height: 1024},
				{Key: "1024x1024", Width: 1024, Height: 1024},
				{Key: "fit_480", Width: 480, Height: 480, Mode: "fit"},
				{Key: "fit_1024", Width: 1024, Height: 1024, Mode: "fit"},
			}),
			OutputFormat:    validateChoice(getEnv("IMAGE_OUTPUT_FORMAT", "auto"), []string{"auto", "jpeg", "webp"}, "auto"),
			JPEGProgressive: getEnvBool("IMAGE_JPEG_PROGRESSIVE", true),
			JPEGQuality:     clampInt(getEnvInt("IMAGE_JPEG_QUALITY", 82), 1, 100),
			WebPQuality:     clampInt(getEnvInt("IMAGE_WEBP_QUALITY", 82), 1, 100),
			ResizePolicy:    validateChoice(getEnv("IMAGE_RESIZE_POLICY", "smart-cover"), []string{"fit", "cover-center", "smart-cover"}, "smart-cover"),
			Privacy: ImagePrivacyConfig{
				BlurRadius:                  clampInt(getEnvInt("IMAGE_BLUR_RADIUS", 24), 1, 64),
				FaceBlurRadius:              clampInt(getEnvInt("IMAGE_FACE_BLUR_RADIUS", 16), 1, 64),
				FaceDetectionMaxDimension:   clampInt(getEnvInt("IMAGE_FACE_DETECTION_MAX_DIMENSION", 1280), 128, 4096),
				FaceDetectionScoreThreshold: clampFloat(getEnvFloat("IMAGE_FACE_DETECTION_SCORE_THRESHOLD", 0.8), 0.1, 0.99),
				FaceDetectionNMSThreshold:   clampFloat(getEnvFloat("IMAGE_FACE_DETECTION_NMS_THRESHOLD", 0.3), 0.1, 0.99),
				WorkingPixels:               clampInt(getEnvInt("IMAGE_WORKING_PIXELS", 12_000_000), 1_000_000, 100_000_000),
			},
			ProcessSlots: clampInt(getEnvInt("IMAGE_PROCESS_SLOTS", 1), 1, 8),
		},
		Pinning: PinningConfig{
			Retries:      getEnvInt("PINNING_RETRIES", 3),
			RetryDelayMs: getEnvInt("PINNING_RETRY_DELAY_MS", 1000),
		},
		Unpin: UnpinConfig{
			TTL:        getEnvDuration("UNPIN_TTL", 24*time.Hour),
			GCInterval: getEnvDuration("UNPIN_GC_INTERVAL", 1*time.Hour),
			StorePath:  getEnv("UNPIN_STORE_PATH", "/data/unpin-store.json"),
		},
		CORS: CORSConfig{
			AllowedOrigins: corsOrigins,
			AllowedHeaders: getEnvSlice("CORS_ALLOWED_HEADERS", []string{
				"Origin", "X-Requested-With", "Content-Type", "Accept", "X-API-Key",
			}),
		},
		Video: VideoConfig{
			MaxDurationSec:     getEnvInt("VIDEO_MAX_DURATION_SEC", 2400),
			MaxSizeBytes:       getEnvInt64("VIDEO_MAX_SIZE_MB", 1024) * 1024 * 1024,
			SegmentDurationSec: getEnvInt("VIDEO_SEGMENT_DURATION_SEC", 4),
			MaxLongSide:        clampInt(getEnvInt("VIDEO_MAX_LONG_SIDE", 1280), 160, 4096),
			FFmpegPath:         validateBinaryPath(getEnv("FFMPEG_PATH", "ffmpeg"), "ffmpeg"),
			FFprobePath:        validateBinaryPath(getEnv("FFPROBE_PATH", "ffprobe"), "ffprobe"),
			TempDir:            getEnv("VIDEO_TEMP_DIR", "/tmp/video_processing"),
			ThumbnailVariants: getEnvImageVariants("VIDEO_THUMBNAIL_VARIANTS", []ImageVariant{
				{Key: "180x320", Width: 180, Height: 320},
				{Key: "360x640", Width: 360, Height: 640},
				{Key: "720x1280", Width: 720, Height: 1280},
			}),
			ThumbnailTimeSec: getEnvFloat("VIDEO_THUMBNAIL_TIME_SEC", 1.0),
			ThumbnailQScale:  clampInt(getEnvInt("VIDEO_THUMBNAIL_QSCALE", 3), 1, 31),
		},
		Auth: AuthConfig{
			LuaScript:       getEnv("AUTH_LUA_SCRIPT", ""),
			LuaTimeoutMs:    getEnvInt("AUTH_LUA_TIMEOUT_MS", 3000),
			LuaEnvWhitelist: getEnv("AUTH_LUA_ENV_WHITELIST", "AUTH_SERVICE_URL"),
			LuaMaxMemoryMB:  getEnvInt("AUTH_LUA_MAX_MEMORY_MB", 32),

			HTTPCacheTTL:         getEnvDuration("AUTH_HTTP_CACHE_TTL", 0),
			HTTPCacheNegativeTTL: getEnvDuration("AUTH_HTTP_CACHE_NEGATIVE_TTL", 0),
			HTTPCacheMaxEntries:  getEnvInt("AUTH_HTTP_CACHE_MAX_ENTRIES", 10000),
			LuaPoolSize:          clampInt(getEnvInt("AUTH_LUA_POOL_SIZE", runtime.GOMAXPROCS(0)*4), 0, 1024),
		},
		MediaAccess: MediaAccessConfig{
			AllowUnmanaged: getEnvBool("MEDIA_ALLOW_UNMANAGED", false),
			URL:            getEnv("MEDIA_ACCESS_URL", ""),
			LinkURL:        getEnv("MEDIA_LINK_ACCESS_URL", ""),
			TimeoutMs:      clampInt(getEnvInt("MEDIA_ACCESS_TIMEOUT_MS", 2500), 100, 30000),

			LinkCacheTTL:        getEnvDuration("MEDIA_LINK_CACHE_TTL", 0),
			LinkCacheMaxEntries: getEnvInt("MEDIA_LINK_CACHE_MAX_ENTRIES", 50000),
			CIDCacheTTL:         getEnvDuration("MEDIA_CID_CACHE_TTL", 0),
			MaxIdleConns:        clampInt(getEnvInt("MEDIA_ACCESS_MAX_IDLE_CONNS", 128), 2, 4096),
		},
		MediaGrants: MediaGrantConfig{
			Enabled:   getEnvBool("MEDIA_GRANTS_ENABLED", false),
			ActiveKey: getEnv("MEDIA_GRANT_ACTIVE_KEY", ""),
			Audience:  getEnv("MEDIA_GRANT_AUDIENCE", ""),
			Keys:      getEnv("MEDIA_GRANT_KEYS", ""),
			RedisURL:  getEnv("MEDIA_GRANT_REDIS_URL", ""),
			Namespace: getEnv("MEDIA_GRANT_NAMESPACE", ""),
			// Only for the rollout window, while open tabs of the previous web
			// app still put the session token in addresses.
			QueryTokens: getEnvBool("MEDIA_QUERY_TOKENS", false),
		},
		RateLimit: RateLimitConfig{
			// A single media-heavy page loads many authenticated thumbnails in
			// parallel. Keep the default above that normal browser burst while
			// retaining a configurable per-client limiter for deployments.
			RPS:   getEnvFloat("RATE_LIMIT_RPS", 100),
			Burst: getEnvInt("RATE_LIMIT_BURST", 200),
		},
		PublicMedia: PublicMediaConfig{
			Packages:      getEnvMap("PUBLIC_MEDIA_PACKAGES"),
			Origins:       getEnvSlice("PUBLIC_MEDIA_ORIGINS", nil),
			LinkTTL:       getEnvDuration("PUBLIC_MEDIA_LINK_TTL", 45*time.Minute),
			SigningKey:    os.Getenv("PUBLIC_MEDIA_SIGNING_KEY"),
			AllowNoOrigin: getEnvBool("PUBLIC_MEDIA_ALLOW_NO_ORIGIN", true),
			// A film start is a master, a variant, an init and a few
			// segments; a change of quality adds a variant and an init.
			RateLimit: RateLimitConfig{
				RPS:   getEnvFloat("PUBLIC_MEDIA_RATE_LIMIT_RPS", 20),
				Burst: getEnvInt("PUBLIC_MEDIA_RATE_LIMIT_BURST", 80),
			},
		},
	}
}

// getEnvMap reads name=value pairs separated by commas. A malformed pair
// keeps its whole text as the name, so validation refuses it loudly.
func getEnvMap(key string) map[string]string {
	result := map[string]string{}
	for _, pair := range getEnvSlice(key, nil) {
		name, value, ok := strings.Cut(pair, "=")
		if !ok {
			result[pair] = ""
			continue
		}
		result[strings.TrimSpace(name)] = strings.TrimSpace(value)
	}
	return result
}

// validateBinaryPath accepts a binary name or an absolute path, but rejects traversal.
func validateBinaryPath(path string, def string) string {
	if path == "" || strings.Contains(path, "..") {
		fmt.Fprintf(os.Stderr, "[WARN] Invalid binary path %q. Using default %q.\n", path, def)
		return def
	}
	return path
}

// --- helpers ---

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getEnvSlice(key string, def []string) []string {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	parts := strings.Split(v, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			result = append(result, s)
		}
	}
	return result
}

func getEnvImageVariants(key string, def []ImageVariant) []ImageVariant {
	parts := getEnvSlice(key, nil)
	if len(parts) == 0 {
		return def
	}
	var variants []ImageVariant
	for _, part := range parts {
		part = strings.ToLower(strings.TrimSpace(part))
		if strings.HasPrefix(part, "fit_") {
			side, err := strconv.Atoi(strings.TrimPrefix(part, "fit_"))
			if err != nil || side <= 0 {
				return def
			}
			variants = append(variants, ImageVariant{Key: fmt.Sprintf("fit_%d", side), Width: side, Height: side, Mode: "fit"})
			continue
		}
		wh := strings.Split(part, "x")
		if len(wh) != 2 {
			return def
		}
		w, errW := strconv.Atoi(wh[0])
		h, errH := strconv.Atoi(wh[1])
		if errW != nil || errH != nil || w <= 0 || h <= 0 {
			return def
		}
		variants = append(variants, ImageVariant{Key: fmt.Sprintf("%dx%d", w, h), Width: w, Height: h})
	}
	return variants
}

func validateChoice(value string, allowed []string, def string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, item := range allowed {
		if value == item {
			return value
		}
	}
	return def
}

func clampInt(value, min, max int) int {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func clampFloat(value, min, max float64) float64 {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func getEnvBool(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func getEnvInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func getEnvInt64(key string, def int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return def
	}
	return n
}

func getEnvDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}

func getEnvFloat(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}
