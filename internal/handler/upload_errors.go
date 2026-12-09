package handler

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/borg001/ipfs-filestorage/internal/middleware"
)

// uploadErrorResponse is the stable public contract for validation failures.
// Code is for clients; Message is already localized for direct presentation.
type uploadErrorResponse struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func writeUploadError(w http.ResponseWriter, r *http.Request, status int, code string, details map[string]any) {
	middleware.NoteFailure(r, "upload: "+code)
	writeJSON(w, status, uploadErrorResponse{
		Code:    code,
		Message: localizedUploadMessage(uploadLocale(r), code, details),
		Details: details,
	})
}

func uploadLocale(r *http.Request) string {
	if language := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("lang"))); strings.HasPrefix(language, "ru") {
		return "ru"
	}
	if language := strings.ToLower(r.Header.Get("Accept-Language")); strings.HasPrefix(language, "ru") {
		return "ru"
	}
	return "en"
}

func localizedUploadMessage(locale, code string, details map[string]any) string {
	maxSize := humanFileSize(numberDetail(details, "max_bytes"), locale)
	maxDuration := int(numberDetail(details, "max_duration_sec"))
	if locale == "ru" {
		switch code {
		case "upload_missing_file":
			return "Выберите файл для загрузки."
		case "unsupported_file_type", "unsupported_video_format":
			return "Этот формат файла не поддерживается."
		case "file_too_large", "video_file_too_large":
			return fmt.Sprintf("Размер файла превышает допустимые %s.", maxSize)
		case "upload_request_too_large":
			return fmt.Sprintf("Общий размер загрузки превышает лимит %d байт. Отправьте файлы меньшими группами.", numberDetail(details, "max_request_bytes"))
		case "video_duration_exceeded":
			return fmt.Sprintf("Длительность видео превышает допустимые %d сек.", maxDuration)
		case "video_metadata_invalid":
			return "Не удалось определить параметры видео. Выберите корректный видеофайл."
		case "upload_form_invalid":
			return "Не удалось обработать форму загрузки. Повторите попытку."
		case "upload_storage_unavailable":
			return "Хранилище временно недоступно. Повторите попытку позже."
		case "upload_quota_exceeded":
			return "Лимит загрузок на сегодня исчерпан. Попробуйте завтра."
		case "upload_busy":
			return "Сейчас обрабатывается много видео. Повторите загрузку через несколько минут."
		case "video_encoding_required":
			return "Видео нужно сжать перед загрузкой: подходит MP4 с H.264 и AAC. Обновите страницу и попробуйте снова."
		case "video_resolution_too_large":
			return fmt.Sprintf("Разрешение видео больше 720p: не больше %d точек по длинной стороне и 60 кадров в секунду. Обновите страницу и попробуйте снова.", maxLongSide(details))
		default:
			return "Не удалось загрузить файл. Повторите попытку."
		}
	}

	switch code {
	case "upload_missing_file":
		return "Choose a file to upload."
	case "unsupported_file_type", "unsupported_video_format":
		return "This file format is not supported."
	case "file_too_large", "video_file_too_large":
		return fmt.Sprintf("The file exceeds the %s limit.", maxSize)
	case "upload_request_too_large":
		return fmt.Sprintf("The complete upload exceeds the %d byte limit. Send files in smaller batches.", numberDetail(details, "max_request_bytes"))
	case "video_duration_exceeded":
		return fmt.Sprintf("The video exceeds the %d second duration limit.", maxDuration)
	case "video_metadata_invalid":
		return "Video details could not be read. Choose a valid video file."
	case "upload_form_invalid":
		return "The upload form could not be processed. Try again."
	case "upload_storage_unavailable":
		return "Storage is temporarily unavailable. Try again later."
	case "upload_quota_exceeded":
		return "Today's upload limit is used up. Try again tomorrow."
	case "upload_busy":
		return "Many videos are being processed. Try the upload again in a few minutes."
	case "video_encoding_required":
		return "The video has to be compressed before upload: MP4 with H.264 and AAC. Reload the page and try again."
	case "video_resolution_too_large":
		return fmt.Sprintf("The video is larger than 720p: at most %d pixels on the long side and 60 frames per second. Reload the page and try again.", maxLongSide(details))
	default:
		return "The file could not be uploaded. Try again."
	}
}

func maxLongSide(details map[string]any) int64 {
	if side := numberDetail(details, "max_long_side"); side > 0 {
		return side
	}
	return 1280
}

func numberDetail(details map[string]any, key string) int64 {
	if details == nil {
		return 0
	}
	switch value := details[key].(type) {
	case int64:
		return value
	case int:
		return int64(value)
	case float64:
		return int64(value)
	case string:
		parsed, _ := strconv.ParseInt(value, 10, 64)
		return parsed
	default:
		return 0
	}
}

func humanFileSize(bytes int64, locale string) string {
	if bytes <= 0 {
		if locale == "ru" {
			return "установленный"
		}
		return "configured"
	}
	const megabyte = 1024 * 1024
	const gigabyte = 1024 * megabyte
	if bytes%gigabyte == 0 {
		unit := "GB"
		if locale == "ru" {
			unit = "ГБ"
		}
		return fmt.Sprintf("%d %s", bytes/gigabyte, unit)
	}
	if bytes%megabyte == 0 {
		unit := "MB"
		if locale == "ru" {
			unit = "МБ"
		}
		return fmt.Sprintf("%d %s", bytes/megabyte, unit)
	}
	unit := "KB"
	if locale == "ru" {
		unit = "КБ"
	}
	return fmt.Sprintf("%.1f %s", float64(bytes)/1024, unit)
}

func humanDuration(seconds int, locale string) string {
	if seconds >= 120 && seconds%60 == 0 {
		if locale == "ru" {
			return fmt.Sprintf("%d мин.", seconds/60)
		}
		return fmt.Sprintf("%d min", seconds/60)
	}
	if locale == "ru" {
		return fmt.Sprintf("%d сек.", seconds)
	}
	return fmt.Sprintf("%d sec", seconds)
}
