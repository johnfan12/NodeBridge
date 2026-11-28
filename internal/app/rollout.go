package app

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/hashicorp/yamux"
	"nodebridge/internal/store"
	"nodebridge/internal/updater"
)

func (h *Hub) startRollout(w http.ResponseWriter, r *http.Request, u store.User) {
	var p struct {
		Version string `json:"version"`
		First   string `json:"first"`
	}
	if !decode(w, r, &p) {
		return
	}
	h.updateMu.Lock()
	latest := h.latest
	h.updateMu.Unlock()
	if !updater.ValidVersion(p.Version) || latest.Version != p.Version || latest.CheckedAt.IsZero() {
		fail(w, 400, "请先检查更新")
		return
	}
	var nodes []store.Node
	batch := store.Rollout{ID: randomToken(), Version: p.Version, Running: true}
	h.mu.Lock()
	err := h.Store.Update(func(s *store.State) error {
		if s.Rollout != nil && s.Rollout.Running {
			return errors.New("批量升级进行中")
		}
		if job := s.UpdateTasks["hub"]; updater.Busy(job.Phase) && time.Since(job.At) < 15*time.Minute {
			return errors.New("请等待控制台升级完成")
		}

		for id, n := range s.Nodes {
			if job := s.UpdateTasks[id]; updater.Busy(job.Phase) && time.Since(job.At) < 15*time.Minute {
				continue
			}
			l := h.live[id]
			if l != nil && l.session != nil && !l.session.IsClosed() && time.Since(l.seen) < 45*time.Second && l.status.UpdaterReady && !updater.Busy(l.status.Update.Phase) && updater.Newer(p.Version, l.status.Version) {
				nodes = append(nodes, n)
			}
		}
		sort.Slice(nodes, func(i, j int) bool {
			if nodes[i].ID == p.First || nodes[j].ID == p.First {
				return nodes[i].ID == p.First && nodes[j].ID != p.First
			}
			if nodes[i].Name == nodes[j].Name {
				return nodes[i].ID < nodes[j].ID
			}
			return nodes[i].Name < nodes[j].Name
		})
		if len(nodes) == 0 || nodes[0].ID != p.First {
			return errors.New("首台节点已不可升级，请刷新后重试")
		}
		batch.Total = len(nodes)
		batch.Message = "等待首台节点 " + nodes[0].Name
		s.Rollout = &batch
		s.Record(u.Username, "update.rollout", p.Version+" "+nodes[0].ID)
		return nil
	})
	h.mu.Unlock()
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	go h.runRollout(batch, nodes, u.Username)
	respond(w, 202, batch)
}

func (h *Hub) runRollout(batch store.Rollout, nodes []store.Node, actor string) {
	save := func() error {
		return h.Store.Update(func(s *store.State) error {
			if s.Rollout == nil || s.Rollout.ID != batch.ID {
				return errors.New("升级任务已替换")
			}
			s.Rollout = &batch
			if !batch.Running {
				s.Record(actor, "update.rollout.end", batch.Message)
			}
			return nil
		})
	}
	for _, n := range nodes {
		if h.ctx.Err() != nil {
			return
		}
		batch.Message = "等待 " + n.Name + " 升级并重新连接"
		if err := save(); err != nil {
			return
		}
		job, before, err := h.queueUpdate(n.ID, batch.Version, actor, batch.ID)
		if err == nil {
			err = h.waitUpdated(n.ID, before, job)
		}
		if err != nil {
			batch.Running = false
			batch.Message = fmt.Sprintf("%s：%v；已停止后续下发", n.Name, err)
			_ = save()
			return
		}
		batch.Completed++
	}
	batch.Running = false
	batch.Message = "所有选中节点已升级并重新连接"
	_ = save()
}

func (h *Hub) waitUpdated(id string, before *yamux.Session, job updater.Request) error {
	timeout := time.NewTimer(15 * time.Minute)
	defer timeout.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return h.ctx.Err()
		case <-timeout.C:
			return errors.New("等待新版节点重新连接超时")
		case <-tick.C:
			h.mu.Lock()
			l := h.live[id]
			if l == nil {
				h.mu.Unlock()
				return errors.New("节点已移除")
			}
			status := l.status
			online := l.session != nil && l.session != before && !l.session.IsClosed() && time.Since(l.seen) < 45*time.Second
			h.mu.Unlock()
			if status.Update.ID != job.ID || status.Update.Version != job.Version {
				continue
			}
			switch status.Update.Phase {
			case "failed", "rolled_back":
				return fmt.Errorf("升级失败或回滚 %s", status.Update.Message)
			case "succeeded":
				if online && status.Version == job.Version {
					return nil
				}
			}
		}
	}
}
