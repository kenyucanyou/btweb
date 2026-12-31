// btweb: 单文件 BT 下载器 + 下载目录文件管理
//
// 依赖: github.com/anacrolix/torrent（DHT / Tracker / PEX / 续传 / 限速）、golang.org/x/time/rate
// Web 层只用标准库。
// 磁盘剩余空间: Linux/macOS 走 disk_unix.go，Windows 走 disk_windows.go。
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"github.com/anacrolix/torrent/storage"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"
)

// ---------------------------------------------------------------- 配置 ----

type Config struct {
	Listen          string `json:"listen"`
	Username        string `json:"username"`
	Password        string `json:"password"`
	StorageDir      string `json:"storage_dir"`
	DownloadLimitKB int    `json:"download_limit_kb"`
	UploadLimitKB   int    `json:"upload_limit_kb"`
	BTPort          int    `json:"bt_port"`
	UPnP            bool   `json:"upnp"`
}

const stateFileName = "tasks.json"

func loadConfig(p string) (Config, string, error) {
	dir := filepath.Dir(p)
	cfg := Config{Listen: ":8090", Username: "admin", Password: "123", StorageDir: "./data"}

	raw, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		// 首次运行：生成随机密码并写入一份配置
		pw := randomToken(9)
		cfg.Password = pw
		b, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.WriteFile(p, append(b, '\n'), 0o600); err != nil {
			return cfg, dir, err
		}
		log.Printf("未找到配置文件，已生成 %s", p)
		log.Printf("登录用户名: %s   密码: %s  （请尽快修改）", cfg.Username, pw)
		return cfg, dir, nil
	}
	if err != nil {
		return cfg, dir, err
	}
	if err := json.Unmarshal(cleanJSON(raw), &cfg); err != nil {
		return cfg, dir, fmt.Errorf("解析 %s 失败: %w", p, err)
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8090"
	}
	if cfg.Username == "" {
		cfg.Username = "admin"
	}
	if cfg.StorageDir == "" {
		cfg.StorageDir = "./data"
	}
	if cfg.Password == "" {
		return cfg, dir, errors.New("config.json 里 password 不能为空")
	}
	return cfg, dir, nil
}

// cleanJSON 去掉手写 JSON 里的 // 、/* */ 注释和对象/数组末尾多余的逗号。
func cleanJSON(b []byte) []byte {
	// 第一遍：去注释
	out := make([]byte, 0, len(b))
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(b) {
			if b[i+1] == '/' {
				for i < len(b) && b[i] != '\n' {
					i++
				}
				if i < len(b) {
					out = append(out, '\n')
				}
				continue
			}
			if b[i+1] == '*' {
				i += 2
				for i+1 < len(b) && !(b[i] == '*' && b[i+1] == '/') {
					i++
				}
				i++
				continue
			}
		}
		out = append(out, c)
	}
	// 第二遍：去尾随逗号
	res := make([]byte, 0, len(out))
	inStr, esc = false, false
	for i := 0; i < len(out); i++ {
		c := out[i]
		if inStr {
			res = append(res, c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			res = append(res, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(out) && (out[j] == ' ' || out[j] == '\t' || out[j] == '\n' || out[j] == '\r') {
				j++
			}
			if j < len(out) && (out[j] == '}' || out[j] == ']') {
				continue // 丢掉这个逗号
			}
		}
		res = append(res, c)
	}
	return res
}

// ---------------------------------------------------------------- 任务 ----

type Task struct {
	ID       uint64
	Magnet   string
	Name     string
	MetaFile string // 缓存到 .btweb/meta 的 metainfo 文件名
	Added    time.Time
	T        *torrent.Torrent

	done     chan struct{} // 任务被移除时关闭，用来唤醒等待元数据的 goroutine
	lastDown int64
	lastUp   int64
	lastTime time.Time
	downRate float64
	upRate   float64
}

type taskView struct {
	ID        uint64  `json:"id"`
	Hash      string  `json:"hash"`
	Name      string  `json:"name"`
	Magnet    string  `json:"magnet,omitempty"`
	Status    string  `json:"status"`
	Have      int64   `json:"have"`
	Length    int64   `json:"length"`
	Progress  float64 `json:"progress"`
	DownRate  float64 `json:"down_rate"`
	UpRate    float64 `json:"up_rate"`
	Peers     int     `json:"peers"`
	Seeds     int     `json:"seeds"`
	TotalPeer int     `json:"total_peers"`
	Files     int     `json:"files"`
	Complete  bool    `json:"complete"`
	Added     int64   `json:"added"`
}

func (tk *Task) view() taskView {
	t := tk.T
	v := taskView{
		ID:       tk.ID,
		Hash:     t.InfoHash().HexString(),
		Name:     tk.Name,
		Magnet:   tk.Magnet,
		DownRate: tk.downRate,
		UpRate:   tk.upRate,
		Added:    tk.Added.Unix(),
	}
	if n := t.Name(); n != "" {
		v.Name = n
	}
	if v.Name == "" {
		v.Name = v.Hash
	}

	if t.Info() == nil {
		v.Status = "获取元数据…"
		return v
	}

	v.Length = t.Length()
	v.Have = t.BytesCompleted()
	if v.Length > 0 {
		v.Progress = float64(v.Have) / float64(v.Length)
		if v.Progress > 1 {
			v.Progress = 1
		}
	}
	v.Complete = v.Length > 0 && v.Have >= v.Length
	v.Files = len(t.Files())

	st := t.Stats()
	v.Peers = st.ActivePeers
	v.Seeds = st.ConnectedSeeders
	v.TotalPeer = st.TotalPeers

	switch {
	case v.Complete && t.Seeding():
		v.Status = "做种中"
	case v.Complete:
		v.Status = "已完成"
	default:
		v.Status = "下载中"
	}
	return v
}

type savedTask struct {
	ID     uint64 `json:"id"`
	Magnet string `json:"magnet"`
	Name   string `json:"name,omitempty"`
	Meta   string `json:"meta,omitempty"`
	Added  int64  `json:"added"`
}

// ---------------------------------------------------------------- App ----

type App struct {
	cfg        Config
	storageDir string
	stateDir   string
	cl         *torrent.Client
	sess       *sessionStore

	mu     sync.Mutex
	tasks  []*Task
	nextID uint64
}

func (a *App) snapshot() []taskView {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]taskView, 0, len(a.tasks))
	for _, tk := range a.tasks {
		out = append(out, tk.view())
	}
	return out
}

// --------------------------- 任务增删 / 持久化 ---------------------------

func (a *App) addMagnet(uri string) (*Task, error) {
	t, err := a.cl.AddMagnet(uri)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, tk := range a.tasks {
		if tk.T == t {
			return tk, nil // 同一个种子已在列表里
		}
	}
	a.nextID++
	tk := &Task{
		ID:     a.nextID,
		Magnet: uri,
		Name:   t.Name(),
		Added:  time.Now(),
		T:      t,
		done:   make(chan struct{}),
	}
	a.tasks = append(a.tasks, tk)
	go a.waitInfo(tk)
	a.saveStateLocked()
	return tk, nil
}

// waitInfo 等元数据到手后开始下载，并把 metainfo 缓存到磁盘（重启后不必再抓元数据）。
func (a *App) waitInfo(tk *Task) {
	t := tk.T
	select {
	case <-t.GotInfo():
	case <-tk.done:
		return
	}

	t.DownloadAll()

	// 缓存 .torrent，下次启动直接 AddTorrent，省掉重新找元数据
	metaName := ""
	if t.Info() != nil {
		metaName = t.InfoHash().HexString() + ".torrent"
		full := filepath.Join(a.stateDir, "meta", metaName)
		tmp := full + ".tmp"
		savedOK := false
		if f, err := os.Create(tmp); err == nil {
			mi := t.Metainfo()
			werr := mi.Write(f)
			cerr := f.Close()
			if werr == nil && cerr == nil && os.Rename(tmp, full) == nil {
				savedOK = true
			} else {
				os.Remove(tmp)
			}
		}
		if !savedOK {
			metaName = ""
		}
	}

	a.mu.Lock()
	if n := t.Name(); n != "" {
		tk.Name = n
	}
	if metaName != "" {
		tk.MetaFile = metaName
	}
	a.saveStateLocked()
	a.mu.Unlock()
}

func (a *App) saveStateLocked() {
	sts := make([]savedTask, 0, len(a.tasks))
	for _, tk := range a.tasks {
		sts = append(sts, savedTask{
			ID:     tk.ID,
			Magnet: tk.Magnet,
			Name:   tk.Name,
			Meta:   tk.MetaFile,
			Added:  tk.Added.Unix(),
		})
	}
	b, err := json.MarshalIndent(sts, "", "  ")
	if err != nil {
		return
	}
	tmp := filepath.Join(a.stateDir, stateFileName+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Printf("保存任务列表失败: %v", err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(a.stateDir, stateFileName)); err != nil {
		log.Printf("保存任务列表失败: %v", err)
	}
}

func (a *App) loadState() {
	b, err := os.ReadFile(filepath.Join(a.stateDir, stateFileName))
	if err != nil {
		return
	}
	var sts []savedTask
	if err := json.Unmarshal(b, &sts); err != nil {
		log.Printf("读取任务列表失败: %v", err)
		return
	}
	n := 0
	for _, st := range sts {
		tk := &Task{
			ID:       st.ID,
			Magnet:   st.Magnet,
			Name:     st.Name,
			MetaFile: st.Meta,
			Added:    time.Unix(st.Added, 0),
			done:     make(chan struct{}),
		}
		if tk.ID > a.nextID {
			a.nextID = tk.ID
		}
		t, err := a.restoreTorrent(st)
		if err != nil {
			log.Printf("恢复任务 %q 失败: %v", st.Name, err)
			continue
		}
		tk.T = t
		a.tasks = append(a.tasks, tk)
		go a.waitInfo(tk)
		n++
	}
	if n > 0 {
		log.Printf("已恢复 %d 个下载任务（断点续传）", n)
	}
}

func (a *App) restoreTorrent(st savedTask) (*torrent.Torrent, error) {
	if st.Meta != "" {
		p := filepath.Join(a.stateDir, "meta", st.Meta)
		if mi, err := metainfo.LoadFromFile(p); err == nil {
			if t, err := a.cl.AddTorrent(mi); err == nil {
				return t, nil
			}
		}
	}
	if st.Magnet == "" {
		return nil, errors.New("没有可用的 magnet 或 metainfo")
	}
	return a.cl.AddMagnet(st.Magnet)
}

// statsLoop 每秒根据计数器增量计算上下行速率（不依赖库内部速率 API）。
func (a *App) statsLoop(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			a.mu.Lock()
			for _, tk := range a.tasks {
				st := tk.T.Stats()
				down := st.BytesReadUsefulData.Int64() // 真正写进磁盘的下载数据
				up := st.BytesWrittenData.Int64()      // 上传的数据块
				if !tk.lastTime.IsZero() {
					if dt := now.Sub(tk.lastTime).Seconds(); dt > 0 {
						tk.downRate = clampRate(float64(down-tk.lastDown) / dt)
						tk.upRate = clampRate(float64(up-tk.lastUp) / dt)
					}
				}
				tk.lastDown, tk.lastUp, tk.lastTime = down, up, now
			}
			a.mu.Unlock()
		}
	}
}

func clampRate(v float64) float64 {
	if v < 0 || v != v { // 负值或 NaN（任务被移除时计数器会归零）
		return 0
	}
	return v
}

// --------------------------- HTTP handlers ---------------------------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"disk":  a.diskInfo(),
		"tasks": a.snapshot(),
	})
}

func (a *App) handleAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Magnet string `json:"magnet"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误")
		return
	}
	added := 0
	var errs []string
	for _, line := range strings.Fields(req.Magnet) {
		if !strings.HasPrefix(strings.ToLower(line), "magnet:") {
			errs = append(errs, "不是 magnet 链接: "+shorten(line, 48))
			continue
		}
		if _, err := a.addMagnet(line); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		added++
	}
	if added == 0 && len(errs) == 0 {
		errs = append(errs, "没有可添加的 magnet 链接")
	}
	writeJSON(w, map[string]any{"ok": len(errs) == 0, "added": added, "errors": errs})
}

func (a *App) handleRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID          uint64 `json:"id"`
		DeleteFiles bool   `json:"delete_files"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误")
		return
	}

	var tk *Task
	a.mu.Lock()
	for i, x := range a.tasks {
		if x.ID == req.ID {
			tk = x
			a.tasks = append(a.tasks[:i], a.tasks[i+1:]...)
			break
		}
	}
	if tk != nil {
		a.saveStateLocked()
	}
	a.mu.Unlock()

	if tk == nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	close(tk.done) // 唤醒可能还在等元数据的 goroutine

	// Drop 之前先记住文件相对路径
	var rels []string
	if req.DeleteFiles && tk.T.Info() != nil {
		for _, f := range tk.T.Files() {
			rels = append(rels, f.Path()) // 形如 "<torrent 名>/<子路径>"
		}
	}

	tk.T.Drop()
	if tk.MetaFile != "" {
		_ = os.Remove(filepath.Join(a.stateDir, "meta", tk.MetaFile))
	}

	var delErrs []string
	if req.DeleteFiles {
		delErrs = a.deleteRelPaths(rels)
	}
	writeJSON(w, map[string]any{"ok": true, "delete_errors": delErrs})
}

// deleteRelPaths 删除 torrent 的文件（含未完成时的 .part 文件），并清理空目录。
func (a *App) deleteRelPaths(rels []string) []string {
	var errs []string
	dirs := map[string]bool{}
	for _, rel := range rels {
		full, _, err := a.resolve(rel)
		if err != nil {
			continue
		}
		for _, p := range []string{full, full + ".part"} {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Sprintf("删除 %s 失败: %v", filepath.Base(p), err))
			}
		}
		dirs[filepath.Dir(full)] = true
	}
	prefix := a.storageDir + string(os.PathSeparator)
	for d := range dirs {
		for d != a.storageDir && strings.HasPrefix(d, prefix) {
			if err := os.Remove(d); err != nil { // 非空就停
				break
			}
			d = filepath.Dir(d)
		}
	}
	return errs
}

func (a *App) handleFiles(w http.ResponseWriter, r *http.Request) {
	full, clean, err := a.resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	des, err := os.ReadDir(full)
	if err != nil {
		switch {
		case os.IsNotExist(err):
			writeErr(w, http.StatusNotFound, "目录不存在")
		case os.IsPermission(err):
			writeErr(w, http.StatusForbidden, "没有权限读取该目录")
		default:
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	type fileEntry struct {
		Name  string `json:"name"`
		Path  string `json:"path"`
		IsDir bool   `json:"is_dir"`
		Size  int64  `json:"size"`
		Mod   int64  `json:"mod"`
	}
	const maxEntries = 2000
	entries := make([]fileEntry, 0, len(des))
	for _, de := range des {
		if de.Type()&os.ModeSymlink != 0 {
			continue // 不展示符号链接，避免越出下载目录
		}
		fi, err := de.Info()
		if err != nil {
			continue
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			continue
		}
		name := de.Name()
		entries = append(entries, fileEntry{
			Name:  name,
			Path:  joinRel(clean, name),
			IsDir: fi.IsDir(),
			Size:  fi.Size(),
			Mod:   fi.ModTime().Unix(),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	truncated := false
	if len(entries) > maxEntries {
		entries = entries[:maxEntries]
		truncated = true
	}

	parent := ""
	if clean != "" {
		parent = path.Dir(clean)
		if parent == "." {
			parent = ""
		}
	}
	writeJSON(w, map[string]any{
		"path":      clean,
		"parent":    parent,
		"entries":   entries,
		"truncated": truncated,
		"disk":      a.diskInfo(),
	})
}

func (a *App) handleDownload(w http.ResponseWriter, r *http.Request) {
	full, _, err := a.resolve(r.PathValue("path"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	fi, err := os.Lstat(full)
	if err != nil || fi.IsDir() {
		http.Error(w, "文件不存在", http.StatusNotFound)
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		http.Error(w, "不允许下载符号链接", http.StatusForbidden)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()

	name := filepath.Base(full)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

func (a *App) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误")
		return
	}
	full, clean, err := a.resolve(req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if clean == "" {
		writeErr(w, http.StatusBadRequest, "不能删除下载根目录")
		return
	}
	if _, err := os.Lstat(full); err != nil {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	if err := os.RemoveAll(full); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// --------------------------- 路径与磁盘 ---------------------------

var errBadPath = errors.New("非法路径")

// resolve 把 "/" 分隔的相对路径解析成下载目录下的绝对路径，并阻止 ".." 越界。
func (a *App) resolve(rel string) (full, clean string, err error) {
	rel = strings.ReplaceAll(rel, "\\", "/")
	clean = path.Clean("/" + rel) // 前面加 "/" 让 ".." 无法逃出去
	clean = strings.TrimPrefix(clean, "/")
	if clean == "." {
		clean = ""
	}
	full = filepath.Join(a.storageDir, filepath.FromSlash(clean))
	if full != a.storageDir && !strings.HasPrefix(full, a.storageDir+string(os.PathSeparator)) {
		return "", "", errBadPath
	}
	return full, clean, nil
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

type diskInfo struct {
	Path  string `json:"path"`
	Free  uint64 `json:"free"`
	Total uint64 `json:"total"`
	OK    bool   `json:"ok"`
	Err   string `json:"err,omitempty"`
}

// diskInfo 的底层实现见 disk_unix.go / disk_windows.go（diskFree）。
func (a *App) diskInfo() diskInfo {
	di := diskInfo{Path: a.storageDir}
	free, total, err := diskFree(a.storageDir)
	if err != nil {
		di.Err = err.Error()
		return di
	}
	di.Total, di.Free, di.OK = total, free, true
	return di
}

// --------------------------- 登录 / 会话 ---------------------------

const (
	cookieName = "btweb_sid"
	sessionTTL = 7 * 24 * time.Hour
)

type sessionStore struct {
	mu     sync.Mutex
	tokens map[string]time.Time
}

func (s *sessionStore) new() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	s.tokens[tok] = time.Now().Add(sessionTTL)
	s.mu.Unlock()
	return tok
}

func (s *sessionStore) valid(tok string) bool {
	if tok == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.tokens[tok]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.tokens, tok)
		return false
	}
	return true
}

func (s *sessionStore) remove(tok string) {
	s.mu.Lock()
	delete(s.tokens, tok)
	s.mu.Unlock()
}

func (a *App) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(cookieName); err == nil && a.sess.valid(c.Value) {
			next(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/dl/") {
			writeErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
}

func (a *App) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil && a.sess.valid(c.Value) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	errHTML := ""
	if r.URL.Query().Get("e") != "" {
		errHTML = `<p class="err">用户名或密码错误</p>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, strings.Replace(loginHTML, "<!--ERR-->", errHTML, 1))
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/login?e=1", http.StatusSeeOther)
		return
	}
	user := r.PostFormValue("username")
	pass := r.PostFormValue("password")
	uOK := subtle.ConstantTimeCompare([]byte(user), []byte(a.cfg.Username)) == 1
	pOK := subtle.ConstantTimeCompare([]byte(pass), []byte(a.cfg.Password)) == 1
	if !(uOK && pOK) {
		http.Redirect(w, r, "/login?e=1", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    a.sess.new(),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.sess.remove(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, indexHTML)
}

// --------------------------- 路由 ---------------------------

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", a.handleLoginPage)
	mux.HandleFunc("POST /login", a.handleLogin)
	mux.HandleFunc("POST /logout", a.handleLogout)

	mux.HandleFunc("GET /{$}", a.auth(a.handleIndex))
	mux.HandleFunc("GET /api/status", a.auth(a.handleStatus))
	mux.HandleFunc("POST /api/add", a.auth(a.handleAdd))
	mux.HandleFunc("POST /api/remove", a.auth(a.handleRemove))
	mux.HandleFunc("GET /api/files", a.auth(a.handleFiles))
	mux.HandleFunc("POST /api/delete", a.auth(a.handleDelete))
	mux.HandleFunc("GET /dl/{path...}", a.auth(a.handleDownload))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- main ----

func main() {
	cfgPath := flag.String("config", "config.json", "config.json 路径")
	flag.Parse()

	cfg, cfgDir, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	storageDir := cfg.StorageDir
	if !filepath.IsAbs(storageDir) {
		storageDir = filepath.Join(cfgDir, storageDir) // 相对路径按配置文件所在目录解析
	}
	if storageDir, err = filepath.Abs(storageDir); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		log.Fatalf("创建下载目录 %s 失败: %v", storageDir, err)
	}

	stateDir := filepath.Join(cfgDir, ".btweb")
	if err := os.MkdirAll(filepath.Join(stateDir, "meta"), 0o755); err != nil {
		log.Fatalf("创建状态目录失败: %v", err)
	}

	// 断点续传用的分片完成度数据库（.torrent.bolt.db）放到 .btweb/pieces，
	// 不再出现在下载目录里。这块 storage 由我们自己负责 Close。
	pc, err := storage.NewDefaultPieceCompletionForDir(filepath.Join(stateDir, "pieces"))
	if err != nil {
		log.Fatalf("打开完成度数据库失败: %v", err)
	}
	store := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   storageDir,
		PieceCompletion: pc,
	})

	// ---- BT 引擎：DHT / Tracker / PEX 默认开启，Seed=true 下载完继续做种 ----
	tcfg := torrent.NewDefaultClientConfig()
	tcfg.DataDir = storageDir
	tcfg.DefaultStorage = store
	tcfg.Seed = true
	tcfg.ListenPort = cfg.BTPort // 0 = 随机端口
	tcfg.NoDefaultPortForwarding = !cfg.UPnP
	if cfg.DownloadLimitKB > 0 {
		tcfg.DownloadRateLimiter = rate.NewLimiter(rate.Limit(int64(cfg.DownloadLimitKB)<<10), 0)
	}
	if cfg.UploadLimitKB > 0 {
		tcfg.UploadRateLimiter = rate.NewLimiter(rate.Limit(int64(cfg.UploadLimitKB)<<10), 0)
	}
	cl, err := torrent.NewClient(tcfg)
	if err != nil {
		store.Close()
		log.Fatalf("启动 BT 引擎失败: %v", err)
	}

	a := &App{
		cfg:        cfg,
		storageDir: storageDir,
		stateDir:   stateDir,
		cl:         cl,
		sess:       &sessionStore{tokens: map[string]time.Time{}},
	}
	a.loadState()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.statsLoop(ctx)

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		cl.Close()
		store.Close()
		log.Fatalf("监听 %s 失败: %v", cfg.Listen, err)
	}
	srv := &http.Server{
		Handler:           a.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	addr := cfg.Listen
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	log.Printf("Web 面板: http://%s/", addr)
	log.Printf("下载目录: %s", storageDir)
	log.Printf("BT 监听端口: %d", cl.LocalPort())

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("HTTP 服务异常退出: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig

	log.Println("正在退出…")
	shCtx, shCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shCancel()
	_ = srv.Shutdown(shCtx)
	cancel()
	cl.Close()
	store.Close()
}

// ---------------------------------------------------------------- 小工具 ----

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func shorten(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ---------------------------------------------------------------- 页面 ----

const loginHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>登录 · BT 下载</title>
<style>
:root{color-scheme:light}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:#eef1f5;color:#1f2430;font:14px/1.5 system-ui,-apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif}
form{background:#fbfcfd;border:1px solid #dde2ea;border-radius:12px;padding:26px;width:min(340px,92vw);box-shadow:0 6px 24px rgba(16,24,40,.08)}
h1{margin:0 0 16px;font-size:17px;color:#111827}
input{width:100%;padding:9px 10px;margin-bottom:10px;background:#fff;border:1px solid #cfd6e0;border-radius:8px;color:#1f2430;font:inherit}
input:focus{outline:2px solid #a9c4f5;outline-offset:1px;border-color:#7ba7ee}
button{width:100%;padding:9px;border:0;border-radius:8px;background:#2563eb;color:#fff;font:inherit;font-weight:600;cursor:pointer}
button:hover{filter:brightness(1.07)}
.err{color:#b42318;font-size:13px;margin:0 0 10px}
</style></head>
<body>
<form method="post" action="/login">
<h1>BT 下载面板</h1>
<!--ERR-->
<input name="username" placeholder="用户名" autocomplete="username" autofocus>
<input name="password" type="password" placeholder="密码" autocomplete="current-password">
<button type="submit">登录</button>
</form>
</body></html>`

const indexHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>BT 下载面板</title>
<style>
:root{color-scheme:light}
*{box-sizing:border-box}
body{margin:0;background:#eef1f5;color:#1f2430;font:14px/1.5 system-ui,-apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif}
header{display:flex;gap:16px;align-items:center;padding:14px 18px;background:#fbfcfd;border-bottom:1px solid #dde2ea;position:sticky;top:0;z-index:5;flex-wrap:wrap}
.brand{font-weight:700;font-size:16px;letter-spacing:.5px;color:#111827}
.disk{margin-left:auto;color:#5b6678;font-size:13px;min-width:240px}
.disk b{color:#1f2430;font-weight:600}
.bar{height:6px;background:#dfe5ee;border-radius:4px;overflow:hidden}
.bar > i{display:block;height:100%;background:linear-gradient(90deg,#3b82f6,#22d3ee)}
main{max-width:1080px;margin:0 auto;padding:18px}
.card{background:#fbfcfd;border:1px solid #dde2ea;border-radius:10px;padding:14px;margin-bottom:14px;box-shadow:0 1px 2px rgba(16,24,40,.04)}
.add{display:flex;gap:10px}
textarea{flex:1;resize:vertical;min-height:52px;background:#fff;color:#1f2430;border:1px solid #cfd6e0;border-radius:8px;padding:10px;font:inherit}
textarea::placeholder{color:#98a2b3}
textarea:focus{outline:2px solid #a9c4f5;outline-offset:1px;border-color:#7ba7ee}
button{cursor:pointer;background:#2563eb;color:#fff;border:0;border-radius:8px;padding:9px 14px;font:inherit;font-weight:600}
button:hover{filter:brightness(1.07)}
button.ghost{background:#fff;border:1px solid #cfd6e0;color:#475467;font-weight:500;padding:6px 10px}
button.ghost:hover{background:#f3f5f8;filter:none}
button.small{padding:4px 9px;font-size:12px;font-weight:500;background:#eff2f6;border:1px solid #d5dbe5;color:#334155}
button.small:hover{background:#e6ebf2;filter:none}
button.danger{background:#fdecec;border:1px solid #f3c3c3;color:#b42318}
button.danger:hover{background:#fbdcdc;filter:none}
.tabs{display:flex;gap:8px;margin:0 0 12px}
.tabs button{background:#fbfcfd;border:1px solid #dde2ea;color:#5b6678;font-weight:500}
.tabs button.active{background:#e8eefb;color:#1d3f8a;border-color:#a9c4f5}
.task{padding:12px 0;border-bottom:1px solid #e4e8ee}
.task:last-child{border-bottom:0}
.task-head{display:flex;gap:10px;align-items:center}
.task-name{font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;flex:1;color:#111827}
.badge{font-size:12px;padding:1px 8px;border-radius:999px;background:#e6eefc;color:#1d4ed8;white-space:nowrap}
.badge.done{background:#e2f5e9;color:#166534}
.badge.seed{background:#e6f3dd;color:#3f6212}
.badge.meta{background:#fdf3d8;color:#8a5a00}
.task .bar{margin:8px 0 6px}
.task-meta{display:flex;flex-wrap:wrap;gap:12px;color:#5b6678;font-size:12.5px;align-items:center}
.task-meta .sp{flex:1}
label.chk{display:inline-flex;align-items:center;gap:5px;cursor:pointer;color:#5b6678}
.empty{color:#8a94a6;padding:16px 0;text-align:center}
.crumbs{display:flex;flex-wrap:wrap;gap:6px;align-items:center;margin-bottom:10px;font-size:13px}
.crumbs a{color:#2563eb;text-decoration:none}
.crumbs a:hover{text-decoration:underline}
.crumbs .sep{color:#a8b1c0}
.frow{display:flex;gap:12px;align-items:center;padding:7px 4px;border-bottom:1px solid #e9edf2}
.frow:last-child{border-bottom:0}
.frow .fname{flex:1;color:#1f2430;text-decoration:none;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.frow .fname:hover{color:#2563eb}
.frow .size{color:#5b6678;font-size:12.5px;width:90px;text-align:right;white-space:nowrap}
.frow .time{color:#8a94a6;font-size:12.5px;width:140px;white-space:nowrap}
.msg{margin-top:8px;font-size:13px;color:#5b6678;min-height:1px}
.msg.err{color:#b42318}
@media(max-width:640px){.frow .time{display:none}.disk{min-width:0}}
</style>
</head>
<body>
<header>
  <div class="brand">BT 下载面板</div>
  <div class="disk" id="disk">磁盘信息加载中…</div>
  <form method="post" action="/logout"><button class="ghost" type="submit">退出</button></form>
</header>
<main>
  <section class="card">
    <form id="addForm" class="add">
      <textarea id="magnet" placeholder="粘贴 magnet:?xt=urn:btih:... 链接，可一次粘贴多条（每行一条）"></textarea>
      <button type="submit">添加下载</button>
    </form>
    <div class="msg" id="msg"></div>
  </section>

  <nav class="tabs">
    <button type="button" data-tab="tasks" class="active">下载任务</button>
    <button type="button" data-tab="files">文件</button>
  </nav>

  <section class="card" id="panel-tasks">
    <div id="tasks"><div class="empty">加载中…</div></div>
  </section>

  <section class="card" id="panel-files" hidden>
    <div class="crumbs" id="crumbs"></div>
    <div id="files"><div class="empty">加载中…</div></div>
  </section>
</main>
<script>
"use strict";
const $ = (s) => document.querySelector(s);

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined && text !== null) e.textContent = String(text);
  return e;
}

function fmtBytes(n) {
  n = Number(n) || 0;
  const u = ["B", "KB", "MB", "GB", "TB", "PB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  let s;
  if (i === 0) s = String(Math.round(n));
  else if (n >= 100) s = n.toFixed(0);
  else if (n >= 10) s = n.toFixed(1);
  else s = n.toFixed(2);
  return s + " " + u[i];
}

function fmtTime(ts) {
  if (!ts) return "";
  const d = new Date(ts * 1000);
  const p = (x) => (x < 10 ? "0" : "") + x;
  return d.getFullYear() + "-" + p(d.getMonth() + 1) + "-" + p(d.getDate()) + " " + p(d.getHours()) + ":" + p(d.getMinutes());
}

async function api(url, body) {
  const opt = { headers: {} };
  if (body !== undefined) {
    opt.method = "POST";
    opt.headers["Content-Type"] = "application/json";
    opt.body = JSON.stringify(body);
  }
  const r = await fetch(url, opt);
  if (r.status === 401) { location.href = "/login"; throw new Error("未登录"); }
  let j = null;
  try { j = await r.json(); } catch (e) {}
  if (!r.ok) throw new Error((j && j.error) || ("HTTP " + r.status));
  return j;
}

function setMsg(text, isErr) {
  const m = $("#msg");
  m.textContent = text || "";
  m.className = "msg" + (isErr ? " err" : "");
}

/* ---------------- 磁盘 ---------------- */

function renderDisk(d) {
  const box = $("#disk");
  if (!d || !d.ok) { box.textContent = "磁盘: " + ((d && d.err) || "不可用"); return; }
  const used = d.total - d.free;
  const pct = d.total > 0 ? Math.min(100, used / d.total * 100) : 0;
  box.replaceChildren();
  const line = el("div");
  line.append("磁盘剩余 ", el("b", "", fmtBytes(d.free)), " / 共 " + fmtBytes(d.total) + "（" + pct.toFixed(1) + "% 已用）");
  const bar = el("div", "bar");
  const i = el("i");
  i.style.width = pct.toFixed(1) + "%";
  bar.append(i);
  bar.style.marginTop = "6px";
  box.append(line, bar);
}

/* ---------------- 任务列表 ---------------- */

const delFlag = {};
const rowCache = new Map();
let lastTasks = {};

function statusCls(t) {
  if (t.status === "做种中") return "seed";
  if (t.status === "已完成") return "done";
  if (t.status && t.status.indexOf("元数据") >= 0) return "meta";
  return "";
}

function makeRow(t) {
  const root = el("div", "task");
  const head = el("div", "task-head");
  const name = el("div", "task-name");
  const badge = el("span", "badge");
  head.append(name, badge);

  const bar = el("div", "bar");
  const fill = el("i");
  bar.append(fill);

  const meta = el("div", "task-meta");
  const sPct = el("span");
  const sSize = el("span");
  const sDown = el("span");
  const sUp = el("span");
  const sPeers = el("span");
  const sFiles = el("span");
  const sp = el("span", "sp");
  const lab = el("label", "chk");
  const cb = document.createElement("input");
  cb.type = "checkbox";
  lab.append(cb, "同时删除文件");
  const btn = el("button", "small danger", "移除");
  btn.type = "button";
  meta.append(sPct, sSize, sDown, sUp, sPeers, sFiles, sp, lab, btn);

  root.append(head, bar, meta);
  const o = { root: root, name: name, badge: badge, fill: fill, sPct: sPct, sSize: sSize,
              sDown: sDown, sUp: sUp, sPeers: sPeers, sFiles: sFiles, cb: cb, btn: btn, id: t.id };
  cb.onchange = function () { delFlag[t.id] = cb.checked; };
  return o;
}

function updateRow(o, t) {
  o.name.textContent = t.name || t.hash;
  o.name.title = t.name || t.hash;
  o.badge.textContent = t.status;
  o.badge.className = "badge" + (statusCls(t) ? " " + statusCls(t) : "");

  const pct = Math.max(0, Math.min(100, (t.progress || 0) * 100));
  o.fill.style.width = pct.toFixed(1) + "%";
  o.sPct.textContent = pct.toFixed(1) + "%";
  o.sSize.style.display = t.length > 0 ? "" : "none";
  o.sSize.textContent = t.length > 0 ? fmtBytes(t.have) + " / " + fmtBytes(t.length) : "";
  o.sDown.textContent = "↓ " + fmtBytes(t.down_rate) + "/s";
  o.sUp.textContent = "↑ " + fmtBytes(t.up_rate) + "/s";
  o.sPeers.textContent = "连接 " + t.peers + "（种子 " + t.seeds + "）";
  o.sFiles.style.display = t.files ? "" : "none";
  o.sFiles.textContent = t.files ? t.files + " 个文件" : "";
  o.cb.checked = !!delFlag[t.id];
  o.btn.onclick = function () { removeTaskByID(t.id); };
}

function renderTasks(list) {
  const box = $("#tasks");
  const map = {};
  for (const t of list) map[t.id] = t;
  lastTasks = map;

  for (const entry of Array.from(rowCache)) {
    if (!map[entry[0]]) { entry[1].root.remove(); rowCache.delete(entry[0]); }
  }

  if (!list.length) {
    if (!box.querySelector(".empty")) box.append(el("div", "empty", "还没有任务：在上面粘贴 magnet 链接即可。"));
    return;
  }
  const emptyEl = box.querySelector(".empty");
  if (emptyEl) emptyEl.remove();

  for (const t of list) {
    let o = rowCache.get(t.id);
    if (!o) { o = makeRow(t); rowCache.set(t.id, o); }
    updateRow(o, t);
  }
  list.forEach(function (t, i) {
    const o = rowCache.get(t.id);
    const cur = box.children[i];
    if (cur !== o.root) box.insertBefore(o.root, cur || null);
  });
}

async function removeTaskByID(id) {
  const t = lastTasks[id];
  if (!t) return;
  const del = !!delFlag[id];
  const question = del
    ? "移除任务并删除已下载的文件？\n\n" + (t.name || t.hash)
    : "移除任务（保留已下载的文件）？\n\n" + (t.name || t.hash);
  if (!confirm(question)) return;
  try {
    const r = await api("/api/remove", { id: id, delete_files: del });
    if (r.delete_errors && r.delete_errors.length) setMsg("部分文件删除失败: " + r.delete_errors.join("；"), true);
    else setMsg(del ? "已移除任务并删除文件" : "已移除任务（文件保留）", false);
    delete delFlag[id];
    pollStatus();
    loadFiles(curPath);
  } catch (e) {
    setMsg(e.message, true);
  }
}

/* ---------------- 文件浏览 ---------------- */

let curPath = "";

function fileURL(p) {
  return "/dl/" + p.split("/").map(encodeURIComponent).join("/");
}

async function loadFiles(p) {
  try {
    const r = await api("/api/files?path=" + encodeURIComponent(p || ""));
    curPath = r.path;
    renderCrumbs(r.path);
    renderFileList(r);
  } catch (e) {
    setMsg(e.message, true);
  }
}

function renderCrumbs(p) {
  const c = $("#crumbs");
  c.replaceChildren();
  const root = el("a", "", "下载目录");
  root.href = "#";
  root.onclick = function (e) { e.preventDefault(); loadFiles(""); };
  c.append(root);
  if (p) {
    const parts = p.split("/");
    let acc = "";
    for (const part of parts) {
      acc = acc ? acc + "/" + part : part;
      c.append(el("span", "sep", "/"));
      const a = el("a", "", part);
      a.href = "#";
      const target = acc;
      a.onclick = function (e) { e.preventDefault(); loadFiles(target); };
      c.append(a);
    }
  }
  const btn = el("button", "small", "刷新");
  btn.type = "button";
  btn.style.marginLeft = "auto";
  btn.onclick = function () { loadFiles(curPath); };
  c.append(btn);
}

function renderFileList(r) {
  const box = $("#files");
  const rows = [];

  if (r.path) {
    const up = el("div", "frow");
    const a = el("a", "fname", "⬆ 上一级");
    a.href = "#";
    a.onclick = function (e) { e.preventDefault(); loadFiles(r.parent || ""); };
    up.append(a, el("span", "size", ""), el("span", "time", ""), el("span", "size", ""));
    rows.push(up);
  }

  for (const en of r.entries) {
    const row = el("div", "frow");
    const a = el("a", "fname", (en.is_dir ? "📁 " : "📄 ") + en.name);
    a.title = en.name;
    if (en.is_dir) {
      a.href = "#";
      a.onclick = function (e) { e.preventDefault(); loadFiles(en.path); };
    } else {
      a.href = fileURL(en.path);
    }
    const size = el("span", "size", en.is_dir ? "" : fmtBytes(en.size));
    const time = el("span", "time", fmtTime(en.mod));
    const act = el("span");
    const del = el("button", "small danger", "删除");
    del.type = "button";
    const targetPath = en.path, targetName = en.name, targetIsDir = en.is_dir;
    del.onclick = function () { deletePath(targetPath, targetName, targetIsDir); };
    act.append(del);
    row.append(a, size, time, act);
    rows.push(row);
  }

  if (!rows.length) {
    box.replaceChildren(el("div", "empty", "空目录"));
    return;
  }
  if (r.truncated) rows.push(el("div", "empty", "条目过多，仅显示前 2000 项"));
  box.replaceChildren.apply(box, rows);
}

async function deletePath(p, name, isDir) {
  const msg = "确定删除" + (isDir ? "目录" : "文件") + " “" + name + "”？" + (isDir ? "\n目录里的所有内容都会一并删除。" : "");
  if (!confirm(msg)) return;
  try {
    await api("/api/delete", { path: p });
    setMsg("已删除: " + name, false);
    loadFiles(curPath);
  } catch (e) {
    setMsg(e.message, true);
  }
}

/* ---------------- 事件绑定 / 轮询 ---------------- */

document.querySelectorAll(".tabs button").forEach(function (b) {
  b.onclick = function () {
    document.querySelectorAll(".tabs button").forEach(function (x) { x.classList.toggle("active", x === b); });
    const tab = b.dataset.tab;
    $("#panel-tasks").hidden = tab !== "tasks";
    $("#panel-files").hidden = tab !== "files";
    if (tab === "files") loadFiles(curPath);
  };
});

$("#addForm").onsubmit = async function (e) {
  e.preventDefault();
  const v = $("#magnet").value.trim();
  if (!v) return;
  setMsg("正在添加…", false);
  try {
    const r = await api("/api/add", { magnet: v });
    if (r.errors && r.errors.length) setMsg("已添加 " + r.added + " 个；失败: " + r.errors.join("；"), true);
    else { setMsg("已添加 " + r.added + " 个任务", false); $("#magnet").value = ""; }
    pollStatus();
  } catch (err) {
    setMsg(err.message, true);
  }
};

let polling = false;
async function pollStatus() {
  if (polling) return;
  polling = true;
  try {
    const s = await api("/api/status");
    renderDisk(s.disk);
    renderTasks(s.tasks || []);
  } catch (e) {
    /* 网络抖动时静默，下次轮询重试 */
  } finally {
    polling = false;
  }
}

pollStatus();
setInterval(pollStatus, 1000);
</script>
</body>
</html>`
