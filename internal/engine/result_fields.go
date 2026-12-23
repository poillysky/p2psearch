package engine

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

func normalizeExtension(raw string) string {
	ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "."))
	if ext == "" || len(ext) > 8 || strings.ContainsAny(ext, " /\\") {
		return ""
	}
	for _, r := range ext {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return ""
		}
	}
	return ext
}

func deriveExtension(name string) string {
	i := strings.LastIndex(name, ".")
	if i < 0 || i >= len(name)-1 {
		return ""
	}
	return normalizeExtension(name[i+1:])
}

func deriveFileType(ext string) string {
	switch normalizeExtension(ext) {
	case "mp3", "flac", "aac", "ogg", "wav", "m4a", "ape", "wma", "opus":
		return "Audio"
	case "mp4", "mkv", "avi", "wmv", "mov", "mpeg", "mpg", "rmvb", "rm", "flv",
		"ts", "m2ts", "m4v", "webm", "vob":
		return "Video"
	case "jpg", "jpeg", "png", "gif", "bmp", "webp", "tif", "tiff", "svg":
		return "Image"
	case "zip", "rar", "7z", "tar", "gz", "bz2", "xz":
		return "Archive"
	case "iso", "bin", "nrg", "img":
		return "Iso"
	case "pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "txt", "epub", "mobi", "rtf":
		return "Document"
	case "exe", "msi", "apk", "deb", "rpm", "dmg", "pkg":
		return "Program"
	default:
		return ""
	}
}

// betterResultFileName picks the richer of two names for the same hash:
// valid UTF-8 first, then a recognizable extension, then the longer name.
func betterResultFileName(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	av, bv := utf8.ValidString(a), utf8.ValidString(b)
	if av != bv {
		if bv {
			return b
		}
		return a
	}
	aExt, bExt := deriveExtension(a) != "", deriveExtension(b) != ""
	if aExt != bExt {
		if bExt {
			return b
		}
		return a
	}
	if len(b) > len(a) {
		return b
	}
	return a
}
