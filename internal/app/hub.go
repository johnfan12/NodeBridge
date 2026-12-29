package app

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
	"golang.org/x/crypto/bcrypt"
	"nodebridge/internal/buildinfo"
	"nodebridge/internal/store"
	"nodebridge/internal/telemetry"
	"nodebridge/internal/transport"
	"nodebridge/internal/updater"
	"nodebridge/internal/web"
)

type liveNode struct {
	paused      bool
	connections map[net.Conn]struct{}
	listener    net.Listener
	session     *yamux.Session
	status      telemetry.Status
	seen        time.Time
	error       string
}

type attempt struct {
	at    time.Time
	count int
}

type Hub struct {
	siteListeners  map[string]net.Listener
	siteRegisterMu sync.Mutex
	siteSocket     string
	siteMu         sync.Mutex
	siteSessions   map[string]*yamux.Session
	Config         Config
	Store          *store.Store
	Fingerprint    string
	mu             sync.Mutex
	live           map[string]*liveNode
	attempts       map[string]attempt
	ctx            context.Context
	closed         bool
	paused         bool
	dir            string
	stopMonitor    chan struct{}
	monitorDone    chan struct{}
	updates        *updater.Manager
	cacheMu        sync.Mutex
	updateMu       sync.Mutex
	latest         updater.Release
	releaseClient  *http.Client
	releaseSlots   chan struct{}
	version        string
	releaseDial    func(context.Context, string) (net.Conn, error)
}

func NewHub(ctx context.Context, dir string, c Config) (*Hub, error) {
	s, err := store.Open(dir)
	if err != nil {
		return nil, err
	}
	// Fingerprint is read from the validated certificate/key pair.
	cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		s.Close()
		return nil, err
	}
	fp := hashBytes(cert.Certificate[0])
	h := &Hub{siteSocket: "/run/nodebridge-sites.sock", siteListeners: map[string]net.Listener{}, siteSessions: make(map[string]*yamux.Session), Config: c, Store: s, Fingerprint: fp, live: map[string]*liveNode{}, attempts: map[string]attempt{}, ctx: ctx, dir: dir, stopMonitor: make(chan struct{}), monitorDone: make(chan struct{})}
	h.updates = updater.NewManager("hub", dir)
	h.version = buildinfo.Version
	h.releaseClient = updater.HTTPClient(nil)
	h.releaseSlots = make(chan struct{}, 8)
	if b, err := os.ReadFile(filepath.Join(dir, "latest-release.json")); err == nil && len(b) < 16384 {
		_ = json.Unmarshal(b, &h.latest)
		if !updater.ValidVersion(h.latest.Version) || h.latest.URL != updater.Repository+"/releases/tag/"+h.latest.Version {
			h.latest = updater.Release{}
		}
	}
	err = s.Update(func(state *store.State) error {
		if state.Rollout != nil && state.Rollout.Running {
			state.Rollout.Running = false
			state.Rollout.Message = "控制台已重启，批量升级已停止。请核对节点状态后重新发起。"
		}
		if len(state.Users) > 0 {
			return nil
		}
		password := randomToken()[:24]
		hashed, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(dir, "initial-admin.txt"), []byte("username: admin\npassword: "+password+"\n"), 0600); err != nil {
			return err
		}
		state.Users["admin"] = store.User{Username: "admin", Password: string(hashed), Admin: true, Created: time.Now().UTC()}
		state.Record("system", "bootstrap", "admin")
		return nil
	})
	if err != nil {
		s.Close()
		return nil, err
	}
	var nodes []store.Node
	if err = s.View(func(st store.State) error {
		h.paused = st.ForwardingPaused
		for _, n := range st.Nodes {
			nodes = append(nodes, n)
		}
		return nil
	}); err != nil {
		s.Close()
		return nil, err
	}
	for _, n := range nodes {
		ln, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(n.Port)))
		live := &liveNode{listener: ln, paused: n.ForwardingPaused, connections: map[net.Conn]struct{}{}}
		if err != nil {
			live.error = "公网端口被占用: " + err.Error()
			slog.Error("node listener", "node", n.ID, "error", err)
		}
		h.mu.Lock()
		h.live[n.ID] = live
		h.mu.Unlock()
		if ln != nil {
			go h.acceptSSH(n.ID, ln)
		}
	}
	if err := s.View(func(st store.State) error {
		for _, site := range st.Sites {
			if err := h.bindSite(site.Domain, site.Port); err != nil {
				slog.Error("恢复域名转发端口失败", "domain", site.Domain, "error", err)
			}
		}
		return nil
	}); err != nil {
		slog.Error("读取域名配置失败", "error", err)
	}
	go h.monitor()
	return h, nil
}

func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	close(h.stopMonitor)
	h.siteMu.Lock()
	for _, ln := range h.siteListeners {
		ln.Close()
	}
	for _, s := range h.siteSessions {
		s.Close()
	}
	h.siteMu.Unlock()
	for _, l := range h.live {
		if l.listener != nil {
			l.listener.Close()
		}
		if l.session != nil {
			l.session.Close()
		}
	}
	h.mu.Unlock()
	<-h.monitorDone
	h.releaseClient.CloseIdleConnections()
	return h.Store.Close()
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		fail(w, 415, "请发送 JSON 请求")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, 400, "请求数据无效")
		return false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		fail(w, 400, "请求数据无效")
		return false
	}
	return true
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"error": message})
}

func security(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != "GET" && r.Method != "HEAD" {
			if o := r.Header.Get("Origin"); o != "" {
				u, err := url.Parse(o)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					fail(w, 403, "请求来源不允许")
					return
				}
			}
			if r.URL.Path != "/api/enroll" && r.Header.Get("X-NodeBridge-Request") != "1" {
				fail(w, 403, "缺少请求校验头")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{"ok": true, "mode": "hub", "version": h.version})
	})
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		var allow bool
		if err := h.Store.View(func(s store.State) error { allow = s.AllowRegister; return nil }); err != nil {
			fail(w, 500, "读取配置失败")
			return
		}
		respond(w, 200, map[string]any{"mode": "hub", "allow_register": allow, "version": h.version})
	})
	mux.HandleFunc("POST /api/login", h.login)
	mux.HandleFunc("POST /api/register", h.register)
	h.siteRoutes(mux)
	mux.HandleFunc("POST /api/enroll", h.enroll)
	mux.HandleFunc("GET /api/connect", h.connect)
	mux.Handle("GET /api/me", h.auth(false, func(w http.ResponseWriter, r *http.Request, u store.User) { u.Password = ""; respond(w, 200, u) }))
	mux.Handle("POST /api/logout", h.auth(false, h.logout))
	mux.Handle("PUT /api/password", h.auth(false, h.password))
	mux.Handle("GET /api/nodes", h.auth(false, h.nodes))
	mux.Handle("GET /api/updates", h.auth(true, h.updateOverview))
	mux.Handle("POST /api/updates/check", h.auth(true, h.checkUpdate))
	mux.Handle("POST /api/updates/rollout", h.auth(true, h.startRollout))
	mux.Handle("POST /api/updates/hub", h.auth(true, h.startUpdate))
	mux.Handle("POST /api/nodes/{id}/update", h.auth(true, h.startUpdate))
	mux.Handle("GET /api/nodes/{id}/comments", h.auth(false, h.comments))
	mux.Handle("POST /api/nodes/{id}/comments", h.auth(false, h.publishComment))
	mux.Handle("DELETE /api/nodes/{id}/comments/{comment}", h.auth(false, h.deleteComment))
	mux.Handle("GET /api/announcements", h.auth(false, h.announcements))
	mux.Handle("POST /api/announcements", h.auth(true, h.publishAnnouncement))
	mux.Handle("DELETE /api/announcements/{id}", h.auth(true, h.withdrawAnnouncement))
	mux.Handle("GET /api/forwarding", h.auth(false, h.forwardingStatus))
	mux.Handle("PUT /api/forwarding", h.auth(true, h.setForwarding))
	mux.Handle("PUT /api/nodes/{id}/forwarding", h.auth(true, h.setForwarding))
	mux.Handle("POST /api/invites", h.auth(true, h.invite))
	mux.Handle("PATCH /api/nodes/{id}", h.auth(true, h.editNode))
	mux.Handle("DELETE /api/nodes/{id}", h.auth(true, h.deleteNode))
	mux.Handle("GET /api/users", h.auth(true, h.users))
	mux.Handle("POST /api/users", h.auth(true, h.createUser))
	mux.Handle("PATCH /api/users/{username}", h.auth(true, h.editUser))
	mux.Handle("DELETE /api/users/{username}", h.auth(true, h.deleteUser))
	mux.Handle("PUT /api/settings", h.auth(true, h.settings))
	mux.Handle("GET /api/audit", h.auth(true, func(w http.ResponseWriter, r *http.Request, u store.User) {
		var a []store.Audit
		if err := h.Store.View(func(s store.State) error { a = s.Audit; return nil }); err != nil {
			fail(w, 500, "读取审计失败")
			return
		}
		respond(w, 200, a)
	}))
	mux.Handle("/", web.Handler())
	return security(mux)
}

func (h *Hub) auth(admin bool, fn func(http.ResponseWriter, *http.Request, store.User)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("nodebridge_session")
		if err != nil {
			fail(w, 401, "请先登录")
			return
		}
		var user store.User
		var valid bool
		err = h.Store.View(func(s store.State) error {
			session, ok := s.Sessions[hashToken(c.Value)]
			if !ok || time.Now().After(session.Expires) {
				return nil
			}
			user, valid = s.Users[session.Username]
			return nil
		})
		if err != nil {
			fail(w, 500, "读取账号失败")
			return
		}
		if !valid {
			fail(w, 401, "登录已过期")
			return
		}
		if admin && !user.Admin {
			slog.Warn("permission denied", "user", user.Username, "path", r.URL.Path)
			fail(w, 403, "需要管理员权限")
			return
		}
		fn(w, r, user)
	})
}

func (h *Hub) limited(r *http.Request) bool {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for k, v := range h.attempts {
		if now.Sub(v.at) > time.Minute {
			delete(h.attempts, k)
		}
	}
	a := h.attempts[ip]
	if a.at.IsZero() {
		a.at = now
	}
	a.count++
	if len(h.attempts) >= 4096 {
		return true
	}
	h.attempts[ip] = a
	return a.count > 20
}

func (h *Hub) nodes(w http.ResponseWriter, r *http.Request, u store.User) {
	var saved []store.Node
	var daily map[string]store.Daily
	if err := h.Store.View(func(s store.State) error {
		daily = s.Daily
		for _, n := range s.Nodes {
			if !n.VisibleTo(u) {
				continue
			}
			n.CredentialHash = ""
			saved = append(saved, n)
		}
		return nil
	}); err != nil {
		fail(w, 500, "读取节点失败")
		return
	}
	sort.Slice(saved, func(i, j int) bool { return saved[i].Created.Before(saved[j].Created) })
	public, _ := url.Parse(h.Config.PublicURL)
	result := []map[string]any{}
	h.mu.Lock()
	for _, n := range saved {
		l := h.live[n.ID]
		online := l.onlineAt(time.Now())
		row := map[string]any{"id": n.ID, "name": n.Name, "port": n.Port, "host": public.Hostname(), "online": online, "ssh_ready": online && l.status.SSHReady && l.listener != nil && !h.paused && !l.paused && !l.status.ForwardingPaused}
		row["hidden"] = n.Hidden
		row["hub_paused"] = h.paused
		row["forwarding_paused"] = n.ForwardingPaused
		row["node_paused"] = l != nil && l.status.ForwardingPaused
		row["last_seen"] = n.LastSeen
		row["version"] = n.Version
		row["arch"] = n.Arch
		row["gpu_snapshot"] = n.GPUSnapshot
		history := make([]store.Daily, 0, 30)
		for days := 29; days >= 0; days-- {
			date := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
			d := daily[n.ID+"/"+date]
			d.NodeID = n.ID
			d.Date = date
			history = append(history, d)
		}
		row["history"] = history
		if l != nil {
			if l.status.Version != "" {
				row["version"] = l.status.Version
				row["arch"] = l.status.Arch
			}
			row["status"] = l.status
			if !l.seen.IsZero() {
				row["last_seen"] = l.seen
			}
			row["error"] = l.error
		}
		result = append(result, row)
	}
	h.mu.Unlock()
	respond(w, 200, result)
}

func (h *Hub) invite(w http.ResponseWriter, r *http.Request, u store.User) {
	var p struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &p) {
		return
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" || len(p.Name) > 100 {
		fail(w, 400, "节点名称应为 1–100 字符")
		return
	}
	token := randomToken()
	expires := time.Now().Add(15 * time.Minute)
	err := h.Store.Update(func(s *store.State) error {
		for k, v := range s.Invites {
			if time.Now().After(v.Expires) {
				delete(s.Invites, k)
			}
		}
		if len(s.Invites) >= 100 {
			return errors.New("待配对配置过多，请稍后再试")
		}
		s.Invites[hashToken(token)] = store.Invite{Name: p.Name, Expires: expires}
		s.Record(u.Username, "invite.create", p.Name)
		return nil
	})
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	respond(w, 201, map[string]any{"link": EncodePair(Pairing{URL: h.Config.PublicURL, Token: token, Fingerprint: h.Fingerprint, TLSMode: TLSAuto}), "expires": expires})
}

func (h *Hub) enroll(w http.ResponseWriter, r *http.Request) {
	if h.limited(r) {
		fail(w, 429, "请求过于频繁，请稍后再试")
		return
	}
	var p struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &p) {
		return
	}
	credential := randomToken()
	id := randomToken()[:16]
	var n store.Node
	var ln net.Listener
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		fail(w, 503, "控制台正在停止")
		return
	}
	err := h.Store.Update(func(s *store.State) error {
		key := hashToken(p.Token)
		invite, ok := s.Invites[key]
		if !ok || time.Now().After(invite.Expires) {
			return errors.New("配对链接已使用或已过期，请在控制台重新生成")
		}
		used := map[int]bool{}
		for _, node := range s.Nodes {
			used[node.Port] = true
		}
		port := 0
		for candidate := h.Config.PortStart; candidate <= h.Config.PortEnd; candidate++ {
			if used[candidate] {
				continue
			}
			var err error
			ln, err = net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(candidate)))
			if err == nil {
				port = candidate
				break
			}
		}
		if port == 0 {
			return errors.New("公网 SSH 端口池已耗尽或端口无法监听")
		}
		n = store.Node{ID: id, Name: invite.Name, CredentialHash: hashToken(credential), Port: port, Created: time.Now().UTC()}
		s.Nodes[id] = n
		delete(s.Invites, key)
		s.Record("node", "node.enroll", id)
		return nil
	})
	if err == nil {
		h.live[id] = &liveNode{listener: ln, connections: map[net.Conn]struct{}{}}
	}
	h.mu.Unlock()
	if err != nil {
		if ln != nil {
			ln.Close()
		}
		fail(w, 400, err.Error())
		return
	}
	go h.acceptSSH(id, ln)
	respond(w, 201, map[string]any{"node_id": n.ID, "credential": credential, "port": n.Port, "name": n.Name})
}

func (h *Hub) editNode(w http.ResponseWriter, r *http.Request, u store.User) {
	var p struct {
		Name   *string `json:"name"`
		Hidden *bool   `json:"hidden"`
	}
	if !decode(w, r, &p) {
		return
	}
	if p.Name == nil && p.Hidden == nil {
		fail(w, 400, "请指定服务器名称或隐藏状态")
		return
	}
	if p.Name != nil {
		*p.Name = strings.TrimSpace(*p.Name)
		if *p.Name == "" || utf8.RuneCountInString(*p.Name) > 100 {
			fail(w, 400, "节点名称应为 1–100 字符")
			return
		}
	}
	id := r.PathValue("id")
	missing := errors.New("节点不存在")
	var node store.Node
	err := h.Store.Update(func(s *store.State) error {
		var ok bool
		node, ok = s.Nodes[id]
		if !ok {
			return missing
		}
		if p.Name != nil && node.Name != *p.Name {
			s.Record(u.Username, "node.rename", fmt.Sprintf("%s %q → %q", id, node.Name, *p.Name))
			node.Name = *p.Name
		}
		if p.Hidden != nil && node.Hidden != *p.Hidden {
			node.Hidden = *p.Hidden
			action := "node.unhide"
			if node.Hidden {
				action = "node.hide"
			}
			s.Record(u.Username, action, id)
		}
		s.Nodes[id] = node
		return nil
	})
	if errors.Is(err, missing) {
		fail(w, 404, missing.Error())
		return
	}
	if err != nil {
		fail(w, 500, "保存服务器设置失败")
		return
	}
	respond(w, 200, map[string]any{"name": node.Name, "hidden": node.Hidden})
}

func (h *Hub) deleteNode(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	h.mu.Lock()
	err := h.Store.Update(func(s *store.State) error {
		if _, ok := s.Nodes[id]; !ok {
			return errors.New("节点不存在")
		}
		delete(s.Nodes, id)
		delete(s.Comments, id)
		delete(s.UpdateTasks, id)
		for key, d := range s.Daily {
			if d.NodeID == id {
				delete(s.Daily, key)
			}
		}
		s.Record(u.Username, "node.delete", id)
		return nil
	})
	if err == nil {
		if l := h.live[id]; l != nil {
			if l.listener != nil {
				l.listener.Close()
			}
			if l.session != nil {
				l.session.Close()
			}
		}
		delete(h.live, id)
	}
	h.mu.Unlock()
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}

func (h *Hub) connect(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "" {
		fail(w, 403, "节点连接不接受浏览器请求")
		return
	}
	id := r.Header.Get("X-Node-ID")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var valid bool
	if err := h.Store.View(func(s store.State) error {
		n, ok := s.Nodes[id]
		valid = ok && subtle.ConstantTimeCompare([]byte(n.CredentialHash), []byte(hashToken(token))) == 1
		return nil
	}); err != nil {
		fail(w, 500, "读取节点失败")
		return
	}
	if !valid {
		fail(w, 401, "节点凭证无效")
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn := websocket.NetConn(h.ctx, ws, websocket.MessageBinary)
	session, err := yamux.Server(conn, transport.Config())
	if err != nil {
		conn.Close()
		return
	}
	defer session.Close()
	h.mu.Lock()
	live := h.live[id]
	if h.closed || live == nil {
		h.mu.Unlock()
		return
	}
	if live.session != nil {
		live.session.Close()
	}
	live.session = session
	live.seen = time.Time{}
	h.mu.Unlock()
	slog.Info("node connected", "node", id)
	defer func() {
		h.mu.Lock()
		if l := h.live[id]; l != nil && l.session == session {
			l.session = nil
		}
		h.mu.Unlock()
		slog.Info("node disconnected", "node", id)
	}()
	streamCapacity := make(chan struct{}, 32)
	for {
		stream, err := session.AcceptStream()
		if err != nil {
			return
		}
		stream.SetDeadline(time.Now().Add(5 * time.Second))
		var kind [1]byte
		if _, err = io.ReadFull(stream, kind[:]); err != nil {
			stream.Close()
			continue
		}
		if kind[0] == transport.Status {
			h.nodeStatus(id, session, stream)
			stream.Close()
			continue
		}
		if kind[0] != transport.ReleaseDial && kind[0] != transport.ReleaseArchive {
			stream.Close()
			continue
		}
		select {
		case streamCapacity <- struct{}{}:
			go func() {
				defer func() { <-streamCapacity; stream.Close() }()
				if kind[0] == transport.ReleaseArchive {
					h.serveArchive(id, stream)
				} else {
					h.releaseStream(id, stream)
				}
			}()
		default:
			stream.Close()
		}
	}
}

func (h *Hub) acceptSSH(id string, ln net.Listener) {
	// Bound unauthenticated external connections per node; SSH authenticates at the node.
	capacity := make(chan struct{}, 128)
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case capacity <- struct{}{}:
		default:
			conn.Close()
			continue
		}
		go func() { defer func() { <-capacity }(); h.forwardSSH(id, conn) }()
	}
}

func (h *Hub) forwardSSH(id string, conn net.Conn) {
	defer conn.Close()
	h.mu.Lock()
	l := h.live[id]
	var session *yamux.Session
	if !h.closed && !h.paused && l.onlineAt(time.Now()) && !l.paused && !l.status.ForwardingPaused {
		session = l.session
		l.connections[conn] = struct{}{}
	}
	h.mu.Unlock()
	if session == nil {
		return
	}
	defer func() {
		h.mu.Lock()
		delete(l.connections, conn)
		h.mu.Unlock()
	}()
	stream, err := session.OpenStream()
	if err != nil {
		return
	}
	defer stream.Close()
	stream.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err = stream.Write([]byte{transport.SSH}); err != nil {
		return
	}
	var ack [1]byte
	if _, err = io.ReadFull(stream, ack[:]); err != nil || ack[0] != 0 {
		return
	}
	stream.SetDeadline(time.Time{})
	transport.Bridge(conn, stream)
}

func HTTPServer(listen string, handler http.Handler) *http.Server {
	return &http.Server{Addr: listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 75 * time.Second, MaxHeaderBytes: 16 * 1024}
}

func InitHub(dir, listen, publicURL string, start, end int) (Config, error) {
	u, err := validateURL(publicURL)
	if err != nil {
		return Config{}, err
	}
	if start < 1024 || end > 65535 || start > end {
		return Config{}, errors.New("公网端口池应在 1024–65535 之间")
	}
	if _, _, err = net.SplitHostPort(listen); err != nil {
		return Config{}, fmt.Errorf("监听地址无效: %w", err)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return Config{}, err
	}
	cert, key, _, err := certificate(dir, u.Hostname())
	if err != nil {
		return Config{}, err
	}
	c := Config{Mode: "hub", Listen: listen, PublicURL: strings.TrimRight(publicURL, "/"), PortStart: start, PortEnd: end, CertFile: cert, KeyFile: key}
	return c, WriteJSON(filepath.Join(dir, "config.json"), c)
}
