package emby

import (
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

func downloadableVideo(kind, filename string) bool {
	switch kind {
	case "Movie", "Video", "Episode":
		return !strings.EqualFold(path.Ext(filename), ".strm")
	default:
		return false
	}
}

// handleDownload exposes the original NAS video via Emby's LibraryService.
// Resolve the file through the authenticated user's catalog, never a client-supplied path.
func (h *Handler) handleDownload(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.sessionFor(r); !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	ctx, id := r.Context(), r.PathValue("id")
	client := h.fnOf(ctx)
	info, err := h.playInfo(ctx, client, id)
	if err != nil || info == nil || info.Guid != id {
		http.NotFound(w, r)
		return
	}
	if !downloadableVideo(firstNonEmpty(info.Type, info.Item.Type), "") {
		http.Error(w, "No downloadable video", http.StatusNotFound)
		return
	}
	guid := firstNonEmpty(info.MediaGuid, info.Guid)
	// A client may choose a version, but it must belong to this item and be playable.
	version := queryGet(r.URL.Query(), "MediaSourceId")
	var filename string
	if info.Item.CanPlay == 0 || version != "" && version != id && version != guid {
		wanted := guid
		if version != "" && version != id {
			wanted = version
		}
		matched := false
		files, err := h.streamList(ctx, client, id)
		if err == nil && files != nil {
			for _, file := range files.Files {
				if file.Guid == wanted && file.CanPlay != 0 {
					matched = true
					guid, filename = file.Guid, firstNonEmpty(file.FileName, file.Path)
					break
				}
			}
		}
		if !matched {
			http.NotFound(w, r)
			return
		}
	}
	stream, err := client.Stream(ctx, guid, "")
	if err != nil {
		http.Error(w, "Original video unavailable", http.StatusBadGateway)
		return
	}
	if stream.CloudStorageInfo != nil || len(stream.DirectLinkQualities) != 0 ||
		strings.EqualFold(path.Ext(stream.FileStream.Path), ".strm") ||
		strings.EqualFold(path.Ext(stream.FileStream.FileName), ".strm") || strings.EqualFold(path.Ext(filename), ".strm") {
		http.Error(w, "Download requires a local NAS video", http.StatusNotFound)
		return
	}
	filename = firstNonEmpty(stream.FileStream.FileName, stream.FileStream.Path, filename)
	rng := r.Header.Get("Range")
	upRange := rng
	if r.Method == http.MethodHead {
		upRange = "bytes=0-0"
	}
	hdr, status, body, err := client.DownloadMedia(ctx, guid, upRange)
	if err != nil {
		http.Error(w, "Original video unavailable", http.StatusBadGateway)
		return
	}
	defer body.Close()
	if status == http.StatusRequestedRangeNotSatisfiable {
		if cr := hdr.Get("Content-Range"); cr != "" {
			w.Header().Set("Content-Range", cr)
		}
		w.WriteHeader(status)
		return
	}
	ct := hdr.Get("Content-Type")
	if genericMime(ct) {
		ct = firstNonEmpty(mimeForExt(path.Ext(filename)), "application/octet-stream")
	}
	mt, _, _ := mime.ParseMediaType(ct)
	switch {
	case strings.HasPrefix(mt, "video/"), mt == "application/octet-stream", mt == "application/mp4", mt == "application/x-matroska", mt == "application/vnd.rn-realmedia-vbr":
	default:
		http.Error(w, "Upstream did not return a video file", http.StatusBadGateway)
		return
	}
	if encoding := hdr.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		http.Error(w, "Unexpected encoding for original video", http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodHead && status == http.StatusPartialContent {
		size := parseTotalSize(hdr.Get("Content-Range"))
		if size <= 0 {
			http.Error(w, "Unknown upstream video size", http.StatusBadGateway)
			return
		}
		hdr.Del("Content-Range")
		hdr.Set("Content-Length", strconv.FormatInt(size, 10))
		status = http.StatusOK
		if rng != "" {
			start, end, ok := parseClientRange(rng, size)
			if !ok || start >= size || end < start {
				w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			status = http.StatusPartialContent
			hdr.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(size, 10))
			hdr.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		}
	}
	for _, key := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
		if val := hdr.Get(key); val != "" {
			w.Header().Set(key, val)
		}
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", downloadDisposition(filename, ct))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Access-Control-Expose-Headers", "Content-Disposition, Content-Range, Accept-Ranges")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		copyStream(w, body)
	}
}

func downloadDisposition(filename, contentType string) string {
	name := path.Base(strings.ReplaceAll(filename, "\\", "/"))
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name))
	if name == "" || name == "." || name == ".." || name == "/" {
		name = "video"
		switch contentType {
		case "video/mp4", "application/mp4":
			name += ".mp4"
		case "video/x-matroska", "application/x-matroska":
			name += ".mkv"
		}
	}
	return mime.FormatMediaType("attachment", map[string]string{"filename": name})
}
