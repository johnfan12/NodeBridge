package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/hashicorp/yamux"
	"nodebridge/internal/store"
	"nodebridge/internal/transport"
	"nodebridge/internal/updater"
)

type archiveRequest struct{ Version, Arch string }

func (q archiveRequest) valid() bool {
	return updater.ValidVersion(q.Version) && (q.Arch == "amd64" || q.Arch == "arm64")
}

// Keep one archive per architecture. An open file remains readable when replaced.
func (h *Hub) cachedArchive(q archiveRequest) (*os.File, error) {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	dir := filepath.Join(h.dir, "release-cache")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, q.Arch+"-"+q.Version+".tar.gz")
	if f, err := os.Open(path); err == nil {
		return f, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(h.ctx, 3*time.Minute)
	defer cancel()
	data, err := updater.FetchVerifiedArchive(ctx, h.releaseClient, q.Version, q.Arch)
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, "archive-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	closeErr := tmp.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return nil, err
	}
	stale, _ := filepath.Glob(filepath.Join(dir, q.Arch+"-*.tar.gz"))
	for _, old := range stale {
		if old != path {
			os.Remove(old)
		}
	}
	return os.Open(path)
}

func (h *Hub) serveArchive(id string, s *yamux.Stream) {
	var q archiveRequest
	if json.NewDecoder(io.LimitReader(s, 512)).Decode(&q) != nil || !q.valid() {
		return
	}
	if err := h.Store.View(func(st store.State) error {
		job := st.UpdateTasks[id]
		if job.Version != q.Version || !updater.Busy(job.Phase) || st.Nodes[id].Arch != q.Arch {
			return errors.New("无匹配升级任务")
		}
		return nil
	}); err != nil {
		return
	}
	s.SetDeadline(time.Now().Add(4 * time.Minute))
	f, err := h.cachedArchive(q)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > 128<<20 {
		return
	}
	if binary.Write(s, binary.BigEndian, uint64(info.Size())) == nil {
		io.Copy(s, f)
	}
}

func (n *Node) updateArchive(w http.ResponseWriter, r *http.Request) {
	q := archiveRequest{r.PathValue("version"), r.PathValue("arch")}
	if !q.valid() || r.Header.Get("Origin") != "" {
		fail(w, 400, "参数无效")
		return
	}
	n.mu.Lock()
	session := n.session
	n.mu.Unlock()
	if session == nil {
		fail(w, 503, "节点未连接")
		return
	}
	s, err := session.OpenStream()
	if err != nil {
		fail(w, 503, "连接失败")
		return
	}
	defer s.Close()
	s.SetDeadline(time.Now().Add(4 * time.Minute))
	var size uint64
	if _, err = s.Write([]byte{transport.ReleaseArchive}); err != nil || json.NewEncoder(s).Encode(q) != nil || binary.Read(s, binary.BigEndian, &size) != nil || size == 0 || size > 128<<20 {
		fail(w, 502, "缓存不可用")
		return
	}
	w.Header().Set("Content-Length", strconv.FormatUint(size, 10))
	w.Header().Set("Content-Type", "application/octet-stream")
	io.CopyN(w, s, int64(size))
}
