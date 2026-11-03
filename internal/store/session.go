package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 会话（登录态）持久化。
//
// 为什么需要它：旧版本的「登录」只是把访问令牌原样存进 localStorage/Cookie，
// 令牌不变则永远有效，没有任何过期概念。现在登录改为**签发会话**：
// 令牌只在登录时用一次，之后浏览器持有的是带过期时间的会话 ID。
//
// 存储位置：data/sessions.json，与 data.json / config.json 分开——
// 会话是易失数据，没必要混进业务数据里影响导出/备份的体积。
// 进程重启会重新读回文件，所以升级容器不会把所有人踢下线。

// SessionPrefix 会话 ID 前缀。前端靠它区分「会话」与「原始访问令牌」：
// 老版本 localStorage 里存的是无前缀的原始令牌，升级后一律清除并重新登录，
// 否则旧令牌绕过有效期，设置项形同虚设。
const SessionPrefix = "s_"

// MaxCookieAge 永久会话的 Cookie 寿命（秒）。浏览器对 max-age 的上限约 400 天，
// 取这个值等价于「不主动过期」，同时避开个别浏览器把超长值当非法丢弃。
const MaxCookieAge = 400 * 24 * 3600

// Session 一次登录产生的会话。
type Session struct {
	ID        string     `json:"id"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"` // nil = 永久有效（配置为 0）
	RemoteIP  string     `json:"remoteIp,omitempty"`
	UserAgent string     `json:"userAgent,omitempty"`
}

// Expired 会话是否已过期（永久会话恒为 false）。
func (x *Session) Expired(now time.Time) bool {
	return x.ExpiresAt != nil && !now.Before(*x.ExpiresAt)
}

type sessionFile struct {
	Sessions []Session `json:"sessions"`
}

// NewSessionID 生成 32 字节随机会话 ID，带 SessionPrefix。
func NewSessionID() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return SessionPrefix + hex.EncodeToString(b), nil
}

// loadSessions 启动时读回会话并顺手清掉过期的（调用方：New，此时尚未持有锁）。
func (s *Store) loadSessions() error {
	s.sessions = make(map[string]*Session)
	b, err := os.ReadFile(s.sessFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var f sessionFile
	if err := json.Unmarshal(b, &f); err != nil {
		// 会话文件损坏不该阻塞启动：直接丢弃，用户重新登录即可
		return nil
	}
	now := time.Now()
	for i := range f.Sessions {
		x := f.Sessions[i]
		if x.ID == "" || strings.ContainsAny(x.ID, " \t\r\n") || x.Expired(now) {
			continue
		}
		s.sessions[x.ID] = &x
	}
	return nil
}

// saveSessionsLocked 落盘（调用方需持锁）。先写临时文件再 Rename，避免半截文件。
func (s *Store) saveSessionsLocked() error {
	if s.sessFile == "" {
		return nil
	}
	list := make([]Session, 0, len(s.sessions))
	for _, x := range s.sessions {
		list = append(list, *x)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	b, err := json.MarshalIndent(sessionFile{Sessions: list}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.sessFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.sessFile)
}

// CreateSession 签发一个会话。ttl <= 0 表示永久有效。
func (s *Store) CreateSession(ttl time.Duration, remoteIP, userAgent string) (*Session, error) {
	id, err := NewSessionID()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	sess := &Session{ID: id, CreatedAt: now, RemoteIP: remoteIP, UserAgent: userAgent}
	if ttl > 0 {
		exp := now.Add(ttl)
		sess.ExpiresAt = &exp
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[string]*Session)
	}
	// 顺带清掉过期会话：没人访问的旧会话不会走 SessionValid，不清理会一直堆着
	for id, x := range s.sessions {
		if x.Expired(now) {
			delete(s.sessions, id)
		}
	}
	s.sessions[id] = sess
	if err := s.saveSessionsLocked(); err != nil {
		delete(s.sessions, id)
		return nil, err
	}
	return sess, nil
}

// SessionValid 会话是否存在且未过期。过期的顺手删掉（含落盘）。
func (s *Store) SessionValid(id string) bool {
	if id == "" {
		return false
	}
	now := time.Now()

	s.mu.RLock()
	sess, found := s.sessions[id]
	s.mu.RUnlock()
	if !found {
		return false
	}
	if !sess.Expired(now) {
		return true
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.sessions[id]; ok && cur.Expired(time.Now()) {
		delete(s.sessions, id)
		_ = s.saveSessionsLocked()
	}
	return false
}

// SessionInfo 返回会话详情（用于续期/展示剩余时间）。
func (s *Store) SessionInfo(id string) (Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	x, ok := s.sessions[id]
	if !ok {
		return Session{}, false
	}
	return *x, true
}

// DeleteSession 注销单个会话。
func (s *Store) DeleteSession(id string) error {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[id]; !ok {
		return nil
	}
	delete(s.sessions, id)
	return s.saveSessionsLocked()
}

// ClearSessions 清空全部会话（改令牌时用：令牌一换，所有旧登录立即失效）。
func (s *Store) ClearSessions() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) == 0 {
		return nil
	}
	s.sessions = make(map[string]*Session)
	return s.saveSessionsLocked()
}

// PruneSessions 清理过期会话，返回清理条数（启动时与定时器共用）。
func (s *Store) PruneSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	n := 0
	for id, x := range s.sessions {
		if x.Expired(now) {
			delete(s.sessions, id)
			n++
		}
	}
	if n > 0 {
		_ = s.saveSessionsLocked()
	}
	return n
}

// SessionCount 当前有效会话数（设置页展示用）。
func (s *Store) SessionCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now()
	n := 0
	for _, x := range s.sessions {
		if !x.Expired(now) {
			n++
		}
	}
	return n
}

// sessionsFilePath 独立会话文件的路径（测试用）。
func sessionsFilePath(dataDir string) string {
	return filepath.Join(dataDir, "sessions.json")
}
