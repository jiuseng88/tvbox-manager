package store

import (
	"strings"
	"testing"
	"time"
)

// 会话生命周期：签发 → 有效 → 过期/注销 → 失效
func TestSessionLifecycle(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := s.CreateSession(6*time.Hour, "192.168.1.9", "Mozilla/5.0")
	if err != nil {
		t.Fatalf("签发会话失败: %v", err)
	}
	if !strings.HasPrefix(sess.ID, SessionPrefix) {
		t.Fatalf("会话 ID 应带 %q 前缀，实际 %q", SessionPrefix, sess.ID)
	}
	if sess.ExpiresAt == nil {
		t.Fatal("6 小时会话应有过期时间")
	}
	if d := time.Until(*sess.ExpiresAt); d < 5*time.Hour || d > 7*time.Hour {
		t.Fatalf("过期时间不对: %v", d)
	}
	if !s.SessionValid(sess.ID) {
		t.Fatal("刚签发的会话应有效")
	}
	if s.SessionCount() != 1 {
		t.Fatalf("会话数应为 1，实际 %d", s.SessionCount())
	}

	// 注销后立即失效
	if err := s.DeleteSession(sess.ID); err != nil {
		t.Fatalf("注销失败: %v", err)
	}
	if s.SessionValid(sess.ID) {
		t.Fatal("已注销的会话不应有效")
	}
	if s.SessionCount() != 0 {
		t.Fatalf("会话数应为 0，实际 %d", s.SessionCount())
	}
}

// ttl <= 0 = 永久有效（不过期）
func TestSessionPermanent(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := s.CreateSession(0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if sess.ExpiresAt != nil {
		t.Fatalf("永久会话不应有过期时间，实际 %v", sess.ExpiresAt)
	}
	if !s.SessionValid(sess.ID) {
		t.Fatal("永久会话应有效")
	}
}

// 过期会话必须判失效，并顺手从内存里清掉（避免长期运行堆积死会话）
func TestSessionExpiredIsPurged(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Minute)
	s.mu.Lock()
	s.sessions["s_expired_fixture"] = &Session{ID: "s_expired_fixture", CreatedAt: past, ExpiresAt: &past}
	s.mu.Unlock()

	if s.SessionValid("s_expired_fixture") {
		t.Fatal("过期会话不应有效")
	}
	s.mu.RLock()
	_, still := s.sessions["s_expired_fixture"]
	s.mu.RUnlock()
	if still {
		t.Fatal("过期会话应被清除")
	}
}

// 会话落盘：重启（重新 New 同一个目录）后仍然有效，升级容器不会把所有人踢下线
func TestSessionPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := s.CreateSession(6*time.Hour, "", "")
	if err != nil {
		t.Fatal(err)
	}

	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !s2.SessionValid(sess.ID) {
		t.Fatal("重启后会话应仍然有效")
	}

	// 过期项在加载时就被丢弃
	past := time.Now().Add(-time.Hour)
	s2.mu.Lock()
	s2.sessions["s_dead_fixture"] = &Session{ID: "s_dead_fixture", CreatedAt: past, ExpiresAt: &past}
	err = s2.saveSessionsLocked()
	s2.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	s3, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s3.SessionValid("s_dead_fixture") {
		t.Fatal("过期会话不该在加载后存活")
	}
}

// 改令牌时清空全部会话
func TestSessionClear(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.CreateSession(time.Hour, "", "")
	b, _ := s.CreateSession(0, "", "")
	if s.SessionCount() != 2 {
		t.Fatalf("应有 2 个会话，实际 %d", s.SessionCount())
	}
	if err := s.ClearSessions(); err != nil {
		t.Fatal(err)
	}
	if s.SessionValid(a.ID) || s.SessionValid(b.ID) {
		t.Fatal("清空后所有会话都应失效")
	}
}

// 空串、伪造前缀都不能通过（防止 Prefix 命中但表里没有）
func TestSessionInvalidInputs(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "s_", "s_not_exists", "random"} {
		if s.SessionValid(id) {
			t.Fatalf("非法/不存在的会话不应有效: %q", id)
		}
	}
}
