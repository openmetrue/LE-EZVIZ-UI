package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/yapingcat/gomedia/go-codec"
	gomp4 "github.com/yapingcat/gomedia/go-mp4"
	"github.com/yapingcat/gomedia/go-mpeg2"
)

// saveMu serializes saves: remuxing is CPU-bound and two saves at once would
// only slow each other down.
var saveMu sync.Mutex

var errNoVideo = errors.New("no HEVC video in the ring buffer")

type psAU struct {
	data []byte
	pts  uint64
	dts  uint64
}

func hevcHasParams(au []byte) bool {
	return hevcHasTypeRange(au, codec.H265_NAL_VPS, codec.H265_NAL_PPS)
}

// remuxPSToMP4 demuxes the camera MPEG-PS with gomedia — the same demuxer Live
// uses — and muxes the HEVC access units into a progressive MP4 (hvc1). No
// ffmpeg. Samples start at the first IRAP so the clip opens on a keyframe; any
// parameter-set access units just before it are kept so hvcC stays complete.
func remuxPSToMP4(ps []byte, w io.WriteSeeker) error {
	muxer, err := gomp4.CreateMp4Muxer(w)
	if err != nil {
		return err
	}
	tid := muxer.AddVideoTrack(gomp4.MP4_CODEC_H265)

	var (
		au      []byte
		auPTS   uint64
		auDTS   uint64
		started bool
		pre     []psAU
		samples int
		werr    error
	)

	write := func(a psAU) error {
		if !started {
			if !hevcHasIRAP(a.data) {
				if hevcHasParams(a.data) {
					pre = append(pre, a)
				} else {
					pre = pre[:0]
				}
				return nil
			}
			started = true
			for _, p := range pre {
				if err := muxer.Write(tid, p.data, p.pts, p.dts); err != nil {
					return err
				}
			}
			pre = nil
		}
		samples++
		return muxer.Write(tid, a.data, a.pts, a.dts)
	}

	flush := func() error {
		if len(au) == 0 {
			return nil
		}
		a := psAU{data: au, pts: auPTS, dts: auDTS}
		au = nil
		return write(a)
	}

	newDemuxer := func() *mpeg2.PSDemuxer {
		d := mpeg2.NewPSDemuxer()
		d.OnFrame = func(frame []byte, cid mpeg2.PS_STREAM_TYPE, pts, dts uint64) {
			if werr != nil || cid != mpeg2.PS_STREAM_H265 || len(frame) == 0 {
				return
			}
			if len(au) > 0 && pts != auPTS {
				if err := flush(); err != nil {
					werr = err
					return
				}
			}
			if dts == 0 || dts > pts {
				dts = pts
			}
			au = append(au, frame...)
			auPTS, auDTS = pts, dts
		}
		return d
	}

	demuxer := newDemuxer()
	const chunk = 64 << 10
	for off := 0; off < len(ps) && werr == nil; off += chunk {
		end := off + chunk
		if end > len(ps) {
			end = len(ps)
		}
		func() {
			defer func() {
				if recover() != nil {
					demuxer = newDemuxer()
				}
			}()
			_ = demuxer.Input(ps[off:end])
		}()
	}
	if werr != nil {
		return werr
	}
	if err := flush(); err != nil {
		return err
	}
	if samples == 0 {
		return errNoVideo
	}
	return muxer.WriteTrailer()
}

func saveFileName() string {
	return "clip-" + time.Now().Format("2006-01-02_15-04-05") + ".mp4"
}

// remuxClipFile snapshots the MPEG-PS ring and muxes it to a temp MP4.
// Caller must remove tmpPath when done.
func remuxClipFile(r *http.Request) (name, tmpPath string, status int, errMsg string) {
	lang := langOf(r)
	st := streamer.Status()
	if !st.Active() {
		return "", "", http.StatusServiceUnavailable, T(lang, "save.inactive")
	}
	raw, ok := rawRingSnapshot()
	if !ok || len(raw) == 0 {
		return "", "", http.StatusServiceUnavailable, T(lang, "save.empty")
	}
	name = saveFileName()
	tmpFile, err := os.CreateTemp("", "clip-*.mp4")
	if err != nil {
		return "", "", http.StatusInternalServerError, err.Error()
	}
	tmpPath = tmpFile.Name()
	if err := remuxPSToMP4(raw, tmpFile); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		log.Printf("save: remux: %v", err)
		return "", "", http.StatusInternalServerError, "remux: " + err.Error()
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return "", "", http.StatusInternalServerError, err.Error()
	}
	return name, tmpPath, 0, ""
}

func writeJSONErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":%q}`, msg)
}

// handleSave remuxes the live MPEG-PS ring (from stream start, capped by
// -ringSec) and sends the MP4 straight to the browser as a download. Nothing
// is kept on the server.
func handleSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	saveMu.Lock()
	defer saveMu.Unlock()
	name, tmp, code, msg := remuxClipFile(r)
	if code != 0 {
		writeJSONErr(w, code, msg)
		return
	}
	defer os.Remove(tmp)
	f, err := os.Open(tmp)
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		writeJSONErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", fi.Size()))
	w.Header().Set("Cache-Control", "no-store")
	if _, err := io.Copy(w, f); err != nil {
		log.Printf("save: send %s: %v", name, err)
		return
	}
	log.Printf("save: sent %s (%s) to the browser", name, humanSize(fi.Size()))
}

// humanSize is used in save logs.
func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
