package admin

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"openusenet/internal/configbackup"
	"openusenet/internal/store"
)

func (p *Portal) configBackup(w http.ResponseWriter, r *http.Request, _ store.User) {
	switch r.Method {
	case http.MethodGet:
		body, err := configbackup.Export(r.Context(), p.st)
		if err != nil {
			writeErr(w, err)
			return
		}
		name := "openusenet-config-" + time.Now().UTC().Format("20060102T150405Z") + ".tar.gz"
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	case http.MethodPost:
		src, err := backupUpload(w, r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		defer src.Close()
		res, err := configbackup.Restore(r.Context(), p.st, src)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := p.applyLiveObjectStorage(r.Context(), true); err != nil {
			if p.log != nil {
				p.log.Printf("apply restored object storage: %v", err)
			}
			res.Warnings = append(res.Warnings, "object_storage: "+err.Error())
		}
		if p.log != nil {
			p.log.Printf("config backup restored applied=%s", strings.Join(res.Applied, ","))
		}
		writeJSON(w, http.StatusOK, res)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func backupUpload(w http.ResponseWriter, r *http.Request) (io.ReadCloser, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 34<<20)
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(34 << 20); err != nil {
			return nil, fmt.Errorf("backup is too large or not a file upload")
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			return nil, fmt.Errorf("choose a backup file")
		}
		return f, nil
	}
	return io.NopCloser(r.Body), nil
}
