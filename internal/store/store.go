package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"tvbox-manager/internal/model"
)

// Store JSON 文件持久化：内存缓存 + RWMutex + 原子写（临时文件 + Rename）。
type Store struct {
	mu          sync.RWMutex
	dataFile    string
	cfgFile     string
	sessFile    string // 登录会话（data/sessions.json），与业务数据分开存
	data        *model.Data
	cfg         *model.Config
	sessions    map[string]*Session // 受 mu 保护
	lastCreated time.Time           // 见 nowStrictLocked：保证同进程内 CreatedAt 严格递增
}

// nowStrictLocked 返回严格递增的时间戳（调用方需持写锁）。
// Windows 等 platform 的 time.Now 分辨率有限（约 0.5ms），同一批创建的
// 条目可能拿到完全相同的时间；默认排序用 CreatedAt 做保底时，
// 相同时间会让保底序退化成随机的名称序。这里强制每次 +1ns 错开。
func (s *Store) nowStrictLocked() time.Time {
	now := time.Now()
	if !now.After(s.lastCreated) {
		now = s.lastCreated.Add(time.Nanosecond)
	}
	s.lastCreated = now
	return now
}

// Filter 列表过滤条件，全部字段可选
type Filter struct {
	Keyword string // 名称/URL/备注 模糊匹配
	Type    string // single / multi / unknown
	Status  string // ok / fail / unknown
	Group   string
	Enabled string // "true" / "false"
	// NotInSub 只留「启用了却一条可用站点源都没有」的源：
	// 概览上的「未进订阅」卡片点进来就是这批，直接处理掉
	NotInSub bool
	Page     int
	Size     int
	Sort     string // 默认 sort+name；"failFirst" 失效置顶
	SortBy   string // 表头排序键（优先于 Sort）：status/name/type/url/group/latency/checks/fails/time/enabled/sort
	SortDir  string // 表头排序方向：asc / desc
}

// flatOwnersLocked 父源 ID → 名下可用站点源条数（未隐藏且自身启用）。
// 「可用」按订阅输出口径算：父源是否启用由调用方另行判断。
func (s *Store) flatOwnersLocked() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	own := make(map[string]int, len(s.data.Sources))
	for i := range s.data.Flats {
		f := s.data.Flats[i]
		if f.Hidden || !f.Enabled {
			continue
		}
		for _, pid := range f.ParentIDs {
			own[pid]++
		}
	}
	return own
}

// CheckResult 单源探活结果回写
type CheckResult struct {
	Status    string
	HTTPCode  int
	LatencyMs int64
	Msg       string
	Type      string
	Detail    *model.Detail
}

// New 打开/初始化数据目录
func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}
	s := &Store{
		dataFile: filepath.Join(dataDir, "data.json"),
		cfgFile:  filepath.Join(dataDir, "config.json"),
		sessFile: sessionsFilePath(dataDir),
		data:     &model.Data{Version: 1},
		cfg:      nil,
	}
	if err := s.loadConfig(); err != nil {
		return nil, err
	}
	// 会话文件读回并清理过期项：容器重启/升级后用户不必重新登录
	if err := s.loadSessions(); err != nil {
		return nil, err
	}
	if err := s.loadData(); err != nil {
		return nil, err
	}
	// 先把历史上「同一条地址的不同写法」（如带不带尾斜杠）合并掉，
	// 否则订阅里会重复下发同一个地址；再与源列表对账一次：补齐缺失的站点源、
	// 清理孤儿，已有条目（含用户的启用状态/改名/备注/探活结果）原样保留。
	s.mu.Lock()
	merged := s.mergeDuplicateFlatsLocked()
	if merged {
		_ = s.flush()
	}
	s.mu.Unlock()
	if merged {
		fmt.Printf("[store] 已合并重复的站点源（同一地址的不同写法），订阅不再重复下发\n")
	}
	s.resyncAllFlatsLocked()
	return s, nil
}

// ---------- 配置 ----------

func (s *Store) loadConfig() error {
	cfg := model.DefaultConfig()
	var present map[string]bool // config.json 中已有的键，用于判断环境变量是否还需要提供初值

	if b, err := os.ReadFile(s.cfgFile); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		// 首次启动：下面由环境变量填充初值
	} else {
		var raw map[string]json.RawMessage
		fromFile := model.DefaultConfig()
		e := json.Unmarshal(b, &raw)
		if e == nil {
			e = json.Unmarshal(b, &fromFile)
		}
		if e != nil {
			// 配置损坏不阻塞启动：备份后用默认值 + 环境变量重建
			bak := s.cfgFile + ".corrupt." + time.Now().Format("20060102150405")
			_ = os.Rename(s.cfgFile, bak)
			fmt.Printf("[store] config.json 解析失败，已备份到 %s，用默认值重建: %v\n", bak, e)
		} else {
			cfg = fromFile
			present = make(map[string]bool, len(raw))
			for k := range raw {
				present[k] = true
			}
		}
	}

	// 环境变量只在「配置文件里没有该项」时生效（首次启动的初始值）；
	// 之后一律以 config.json（后台「设置」页）为准，可在容器里改完配置再重启。
	applyEnv(&cfg, present)
	sanitizeConfig(&cfg)

	// 旧版本默认 0（关闭）且启动时会把 0 持久化进 config.json，
	// 很多用户因此以为「连续失败自动禁用」坏了。值为 0 时提醒一句，
	// 避免再当成 bug 报上来；是否开启仍以用户配置为准。
	if cfg.AutoDisableAfterFails <= 0 {
		fmt.Printf("[store] 提示: 连续失败自动禁用当前未开启（autoDisableAfterFails=0），需要的话到后台「设置」页填写阈值\n")
	}

	// 令牌为空 = 无鉴权模式：不自动生成，后台 /api/* 不校验，
	// 前端会在登录页与设置页提示尽快设置（是否设置由用户决定）。
	// 首次启动可用环境变量 TOKEN 提供初值；之后以 config.json 为准。
	s.cfg = &cfg
	return s.saveConfigLocked()
}

func (s *Store) saveConfigLocked() error {
	b, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.cfgFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.cfgFile)
}

// Config 返回配置副本
func (s *Store) Config() model.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return *s.cfg
}

// UpdateConfig 修改配置并落盘（Token 为空表示不修改）。
// 这里刻意不再套用环境变量：配置落盘后即以此为准，后台改的端口/令牌/订阅路径不会被覆盖。
func (s *Store) UpdateConfig(cfg model.Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cfg.Token == "" || cfg.Token == "**" {
		cfg.Token = s.cfg.Token
	}
	sanitizeConfig(&cfg)
	s.cfg = &cfg
	return s.saveConfigLocked()
}

// applyEnv 用环境变量填充配置，仅在 config.json 尚未包含该键时生效（即「首次启动的初始值」）。
// present 为配置文件里已有的键；设置 ENV_OVERRIDE=1/true 可强制让环境变量覆盖配置文件。
func applyEnv(cfg *model.Config, present map[string]bool) {
	type binding struct {
		env string
		key string // 对应的 config.json 字段名
		val string
		set func(*model.Config, string)
	}
	var bindings []binding

	add := func(env, key string, set func(*model.Config, string)) {
		v, ok := os.LookupEnv(env)
		if !ok {
			return
		}
		if v = strings.TrimSpace(v); v != "" {
			bindings = append(bindings, binding{env: env, key: key, val: v, set: set})
		}
	}
	addi := func(env, key string, set func(*model.Config, int)) {
		add(env, key, func(c *model.Config, v string) {
			if n, err := strconv.Atoi(v); err == nil {
				set(c, n)
			}
		})
	}
	addb := func(env, key string, set func(*model.Config, bool)) {
		add(env, key, func(c *model.Config, v string) { set(c, envBoolValue(v)) })
	}

	add("TOKEN", "token", func(c *model.Config, v string) { c.Token = v })
	addi("PORT", "port", func(c *model.Config, n int) { c.Port = n })
	add("SUB_PATH", "subPath", func(c *model.Config, v string) { c.SubPath = v })
	addi("CHECK_INTERVAL", "checkIntervalMinutes", func(c *model.Config, n int) {
		if n > 0 {
			c.CheckIntervalMinutes = n
		}
	})
	addi("CHECK_TIMEOUT", "checkTimeoutSeconds", func(c *model.Config, n int) {
		if n > 0 {
			c.CheckTimeoutSeconds = n
		}
	})
	addi("CHECK_CONCURRENCY", "checkConcurrency", func(c *model.Config, n int) {
		if n > 0 {
			c.CheckConcurrency = n
		}
	})
	addb("STARTUP_CHECK", "startupCheck", func(c *model.Config, b bool) { c.StartupCheck = b })
	addi("AUTO_DISABLE_FAILS", "autoDisableAfterFails", func(c *model.Config, n int) { c.AutoDisableAfterFails = n })
	addb("INSECURE_TLS", "insecureSkipVerify", func(c *model.Config, b bool) { c.InsecureSkipVerify = b })
	addb("CHECK_SUB_URLS", "checkSubUrls", func(c *model.Config, b bool) { c.CheckSubURLs = b })
	addb("SHOW_TV", "showTv", func(c *model.Config, b bool) { c.ShowTV = b })
	// 允许访问本机回环地址（本地 TVBox 内置接口这类源）；内网网段不受影响，始终拦截
	addb("ALLOW_LOOPBACK_FETCH", "allowLoopbackFetch", func(c *model.Config, b bool) { c.AllowLoopbackFetch = b })
	// 登录会话有效期（小时）：0 = 永久。只在 config.json 还没有该键时给初值
	addi("SESSION_TTL_HOURS", "sessionTTLHours", func(c *model.Config, n int) {
		if n >= 0 {
			c.SessionTTLHours = n
		}
	})

	if len(bindings) == 0 {
		return
	}

	force := envBool("ENV_OVERRIDE")
	origJSON, _ := json.Marshal(*cfg)
	probe := *cfg // 探针：环境变量全量生效后的结果

	var ignored []binding
	for _, b := range bindings {
		b.set(&probe, b.val)
		if !force && present[b.key] {
			ignored = append(ignored, b) // 配置文件已有该键 → 以配置文件为准
			continue
		}
		b.set(cfg, b.val)
	}
	if len(ignored) == 0 {
		return
	}
	probeJSON, _ := json.Marshal(probe)
	if string(probeJSON) == string(origJSON) {
		return // 环境变量的值与配置文件一致，不必提示
	}

	// 逐字段比对，只列出「取值确实会被改写」的环境变量，避免同值也报警（如 Dockerfile 里的 PORT=8080）
	origM, probeM := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	_ = json.Unmarshal(origJSON, &origM)
	_ = json.Unmarshal(probeJSON, &probeM)
	names := make([]string, 0, len(ignored))
	for _, b := range ignored {
		if string(origM[b.key]) != string(probeM[b.key]) {
			names = append(names, b.env)
		}
	}
	if len(names) == 0 {
		return
	}
	fmt.Printf("[store] 环境变量 %s 已设置，但 config.json 中已有对应配置，本次以配置文件为准（如需强制覆盖：ENV_OVERRIDE=1）\n",
		strings.Join(names, ", "))
}

// sanitizeConfig 兜底修正手改配置文件产生的非法值：
// 0/越界端口、空订阅路径、订阅路径带尾斜杠（会与路由模式冲突）、非法探活参数等。
func sanitizeConfig(cfg *model.Config) {
	if cfg.Port <= 0 || cfg.Port > 65535 {
		cfg.Port = 8080
	}
	sub := strings.TrimRight(strings.TrimSpace(cfg.SubPath), "/")
	if sub == "" {
		sub = "/sub"
	}
	if !strings.HasPrefix(sub, "/") {
		sub = "/" + sub
	}
	cfg.SubPath = sub
	if cfg.CheckIntervalMinutes <= 0 {
		cfg.CheckIntervalMinutes = 360
	}
	if cfg.CheckTimeoutSeconds <= 0 || cfg.CheckTimeoutSeconds > 120 {
		cfg.CheckTimeoutSeconds = 10
	}
	if cfg.CheckConcurrency <= 0 || cfg.CheckConcurrency > 100 {
		cfg.CheckConcurrency = 10
	}
	// 登录有效期：负数非法（0 是合法值 = 永久），回落到默认 6 小时
	if cfg.SessionTTLHours < 0 {
		cfg.SessionTTLHours = 6
	}
}

func envBool(name string) bool {
	return envBoolValue(os.Getenv(name))
}

func envBoolValue(v string) bool {
	v = strings.TrimSpace(v)
	return strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
}

// ---------- 数据 ----------

func (s *Store) loadData() error {
	b, err := os.ReadFile(s.dataFile)
	if os.IsNotExist(err) {
		return nil // 首次启动，空数据
	}
	if err != nil {
		return err
	}
	var d model.Data
	if err := json.Unmarshal(b, &d); err != nil {
		// 数据损坏时不覆盖：改名备份后以空数据启动，避免阻塞服务也避免丢数据
		bak := s.dataFile + ".corrupt." + time.Now().Format("20060102150405")
		_ = os.Rename(s.dataFile, bak)
		fmt.Printf("[store] data.json 解析失败，已备份到 %s，以空数据启动: %v\n", bak, err)
		s.data = &model.Data{Version: 1, Sources: []model.Source{}}
		return nil
	}
	if d.Sources == nil {
		d.Sources = []model.Source{}
	}
	if d.Version == 0 {
		d.Version = 1
	}
	// 「检测中」是只对当前进程有意义的瞬态：上次进程中途退出（崩溃/被 kill）会把
	// 这个状态永久留在文件里，概览就一直显示「检测中」。加载时统一归位为「未检测」。
	for i := range d.Sources {
		if d.Sources[i].Status == model.StatusChecking {
			d.Sources[i].Status = model.StatusUnknown
		}
	}
	for i := range d.Flats {
		if d.Flats[i].Status == model.StatusChecking {
			d.Flats[i].Status = model.StatusUnknown
		}
	}
	s.data = &d
	return nil
}

// flush 原子写入。调用方需持有写锁。
func (s *Store) flush() error {
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.dataFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.dataFile) // 同目录 Rename 原子替换
}

// Save 显式落盘（探活攒批后调用）
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flush()
}

func NewID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "src_" + hex.EncodeToString(b)
}

// clone 深拷贝单条源（Detail 指针也复制，避免读侧与写侧共享可变结构）
func clone(src model.Source) model.Source {
	c := src
	if src.Detail != nil {
		d := *src.Detail
		c.Detail = &d
	}
	return c
}

// List 过滤 + 排序后返回副本（绝不返回内部切片，防止 handler 序列化与探活协程竞争）
func (s *Store) List(f Filter) []model.Source {
	s.mu.RLock()
	out := make([]model.Source, 0, len(s.data.Sources))
	for i := range s.data.Sources {
		out = append(out, clone(s.data.Sources[i]))
	}
	s.mu.RUnlock()

	// 回填「名下可用站点源条数」：列表要能一眼看出哪条源其实不会进订阅
	own := s.flatOwnersLocked()
	for i := range out {
		out[i].FlatCount = own[out[i].ID]
	}

	if f.Keyword != "" {
		kw := strings.ToLower(f.Keyword)
		out = filterSlice(out, func(x model.Source) bool {
			return strings.Contains(strings.ToLower(x.Name), kw) ||
				strings.Contains(strings.ToLower(x.URL), kw) ||
				strings.Contains(strings.ToLower(x.Remark), kw)
		})
	}
	if f.Type != "" && f.Type != "all" {
		out = filterSlice(out, func(x model.Source) bool { return x.Type == f.Type })
	}
	if f.Status != "" && f.Status != "all" {
		out = filterSlice(out, func(x model.Source) bool { return x.Status == f.Status })
	}
	if f.Group != "" && f.Group != "all" {
		out = filterSlice(out, func(x model.Source) bool { return x.Group == f.Group })
	}
	if f.Enabled == "true" || f.Enabled == "false" {
		out = filterSlice(out, func(x model.Source) bool {
			return (f.Enabled == "true") == x.Enabled
		})
	}
	if f.NotInSub {
		out = filterSlice(out, func(x model.Source) bool {
			return x.Enabled && x.FlatCount == 0
		})
	}

	if f.SortBy != "" {
		// 表头排序优先
		sortByHeader(out, func(a, b model.Source) int { return cmpSource(a, b, f.SortBy) }, f.SortDir == "desc", sourceFallback)
	} else {
		sort.SliceStable(out, func(i, j int) bool {
			if f.Sort == "failFirst" {
				if fi, fj := statusRank(out[i].Status), statusRank(out[j].Status); fi != fj {
					return fi < fj
				}
			}
			return cmpSourceAvail(out[i], out[j]) < 0
		})
	}

	// 分页
	if f.Page > 0 && f.Size > 0 {
		start := (f.Page - 1) * f.Size
		if start >= len(out) {
			return []model.Source{}
		}
		end := start + f.Size
		if end > len(out) {
			end = len(out)
		}
		out = out[start:end]
	}
	return out
}

func statusRank(st string) int {
	switch st {
	case model.StatusFail:
		return 0
	case model.StatusOK:
		return 1
	default:
		return 2
	}
}

func filterSlice(in []model.Source, keep func(model.Source) bool) []model.Source {
	out := in[:0:0]
	for _, x := range in {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

// Count 按过滤条件计数（分页前端要总数）
func (s *Store) Count(f Filter) int {
	f.Page, f.Size = 0, 0
	return len(s.List(f))
}

// Get 单条副本
func (s *Store) Get(id string) (model.Source, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.data.Sources {
		if s.data.Sources[i].ID == id {
			return clone(s.data.Sources[i]), true
		}
	}
	return model.Source{}, false
}

// GetByURL 按归一化 URL 查重
func (s *Store) GetByURL(normalizedURL string) (model.Source, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.data.Sources {
		if s.data.Sources[i].URL == normalizedURL {
			return clone(s.data.Sources[i]), true
		}
	}
	return model.Source{}, false
}

// Add 新增（调用方负责归一化与查重）。ID 为空时生成并回填。
func (s *Store) Add(src *model.Source) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if src.ID == "" {
		src.ID = NewID()
	}
	now := s.nowStrictLocked()
	src.CreatedAt = now
	src.UpdatedAt = now
	if src.Group == "" {
		src.Group = "默认"
	}
	if src.Status == "" {
		src.Status = model.StatusUnknown
	}
	if src.Type == "" {
		src.Type = model.TypeUnknown // 空类型等价于「还没探活，不知道是单仓还是多仓」
	}
	s.data.Sources = append(s.data.Sources, *src)
	s.syncFlatsForSourceLocked(*src) // 同步生成站点源
	return s.flush()
}

// Update 修改（fn 在锁内修改副本后写回）
func (s *Store) Update(id string, fn func(*model.Source)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.data.Sources {
		if s.data.Sources[i].ID == id {
			updated := clone(s.data.Sources[i])
			fn(&updated)
			updated.UpdatedAt = time.Now()
			s.data.Sources[i] = updated
			s.syncFlatsForSourceLocked(updated) // 名称/分组/地址/内容变化同步到站点源
			return s.flush()
		}
	}
	return fmt.Errorf("源不存在: %s", id)
}

// UpdateInMemory 探活过程先改内存不落盘
func (s *Store) UpdateInMemory(id string, fn func(*model.Source)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.data.Sources {
		if s.data.Sources[i].ID == id {
			updated := clone(s.data.Sources[i])
			fn(&updated)
			s.data.Sources[i] = updated
			return
		}
	}
}

// Delete 删除，返回实际删除数
func (s *Store) Delete(ids []string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	kept := s.data.Sources[:0]
	n := 0
	for _, x := range s.data.Sources {
		if want[x.ID] {
			n++
			continue
		}
		kept = append(kept, x)
	}
	if n > 0 {
		s.data.Sources = kept
		for _, id := range ids {
			s.removeSourceFlatRefsLocked(id) // 摘除站点源上的父引用，无父则删
			// 直播源同理：父源删了，auto 源只剩孤儿身份，用户可在直播源页清理
			for i := range s.data.LiveSources {
				if containsStr(s.data.LiveSources[i].ParentIDs, id) {
					s.data.LiveSources[i].ParentIDs = removeStr(s.data.LiveSources[i].ParentIDs, id)
				}
			}
		}
		if err := s.flush(); err != nil {
			fmt.Printf("[store] 删除后落盘失败: %v\n", err)
		}
	}
	return n
}

// EnabledSources 订阅输出用：仅启用，按 sort、name 排序，返回副本
func (s *Store) EnabledSources() []model.Source {
	return s.List(Filter{Enabled: "true"})
}

// AllSources 全量副本
func (s *Store) AllSources() []model.Source {
	return s.List(Filter{})
}

// UpdateCheckResult 探活结果回写；persist=true 立即落盘，false 攒批由调用方统一 Save。
// 多仓探活成功后同步展开子仓到站点源。
func (s *Store) UpdateCheckResult(id string, r CheckResult, persist bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	updated := s.updateCheckResultLocked(id, r)
	if updated && persist {
		return s.flush()
	}
	return nil
}

func (s *Store) updateCheckResultLocked(id string, r CheckResult) bool {
	for i := range s.data.Sources {
		if s.data.Sources[i].ID != id {
			continue
		}
		sp := clone(s.data.Sources[i])
		now := time.Now()
		sp.LastCheckAt = &now
		sp.Status = r.Status
		sp.HTTPCode = r.HTTPCode
		sp.LatencyMs = r.LatencyMs
		sp.CheckMsg = r.Msg
		sp.CheckCount++ // 累计检测次数
		if r.Type != "" && r.Status == model.StatusOK {
			sp.Type = r.Type
		}
		// 手动指定的类型优先级最高：探活成功也不覆盖（源站探测失败时靠它进订阅）
		if sp.ForceType != "" {
			sp.Type = sp.ForceType
		}
		if r.Status == model.StatusOK {
			sp.OKStreak++
			sp.FailStreak = 0
			sp.LastOKAt = &now
			if r.Detail != nil {
				sp.Detail = r.Detail // 整体替换，不原地改
			}
		} else {
			sp.FailStreak++
			sp.OKStreak = 0
			sp.FailCount++ // 累计检测不通次数
		}
		// 连续失败自动禁用：放在回写层统一判断，全量探活、单条检测、批量检测、
		// 添加后首检所有路径口径一致（此前只有全量探活会禁用，手动点「检测」
		// 失败再多也永不禁用，被用户当成 bug 报上来）。
		s.autoDisableLocked(&sp.Enabled, &sp.FailStreak, &sp.CheckMsg)
		s.data.Sources[i] = sp
		s.syncFlatsForSourceLocked(sp) // 多仓子仓列表变化同步到站点源
		s.syncLiveSourcesLocked(sp)    // lives[] 变化同步到直播源
		return true
	}
	return false
}

// autoDisableLocked 连续失败自动禁用的统一判断（调用方需持写锁）。
// enabled/failStreak/checkMsg 由调用方传入对应字段，父源与站点源同口径：
// 连续失败达到阈值且仍启用 → 禁用，并在检测结果信息里注明原因。
// 放在回写层而不是探活调度里，是为了让全量探活、手动单条检测、批量检测、
// 添加后首检所有路径的禁用行为完全一致。
func (s *Store) autoDisableLocked(enabled *bool, failStreak *int, checkMsg *string) {
	threshold := 0
	if s.cfg != nil {
		threshold = s.cfg.AutoDisableAfterFails
	}
	if threshold <= 0 || !*enabled || *failStreak < threshold {
		return
	}
	*enabled = false
	*checkMsg += "；已自动禁用"
}

// Groups 所有分组名（去重排序）
func (s *Store) Groups() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := map[string]bool{}
	for i := range s.data.Sources {
		g := s.data.Sources[i].Group
		if g == "" {
			g = "默认"
		}
		seen[g] = true
	}
	out := make([]string, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// BatchAction 批量启用/禁用/删除/改组
func (s *Store) BatchAction(ids []string, action string, group string) (int, error) {
	switch action {
	case "enable", "disable":
		want := (action == "enable")
		n := 0
		for _, id := range ids {
			err := s.Update(id, func(sp *model.Source) { sp.Enabled = want })
			if err == nil {
				n++
			}
		}
		return n, nil
	case "delete":
		return s.Delete(ids), nil
	case "group":
		if group == "" {
			return 0, fmt.Errorf("改组需要 group 参数")
		}
		n := 0
		for _, id := range ids {
			err := s.Update(id, func(sp *model.Source) { sp.Group = group })
			if err == nil {
				n++
			}
		}
		return n, nil
	default:
		return 0, fmt.Errorf("未知批量操作: %s", action)
	}
}

// Stats 概览统计
func (s *Store) Stats(lastRun, nextRun string) model.Stats {
	srcs := s.List(Filter{})
	st := model.Stats{LastRunAt: lastRun, NextRunAt: nextRun}
	groups := map[string]int{}
	for _, x := range srcs {
		st.Total++
		if x.Enabled {
			st.Enabled++
		}
		switch x.Status {
		case model.StatusOK:
			st.OK++
		case model.StatusFail:
			st.Fail++
		case model.StatusChecking:
			st.Checking++ // 检测中是瞬态，别混进 unknown
		default:
			st.Unknown++
		}
		switch x.Type {
		case model.TypeSingle:
			st.Single++
		case model.TypeMulti:
			st.Multi++
		}
		g := x.Group
		if g == "" {
			g = "默认"
		}
		groups[g]++
	}
	st.Groups = len(groups)
	st.GroupDist = make([]model.GroupCount, 0, len(groups))
	for name, n := range groups {
		st.GroupDist = append(st.GroupDist, model.GroupCount{Name: name, Count: n})
	}
	// 数量降序、同数量按名称升序，前端可以直接取前 N 个画条形图
	sort.Slice(st.GroupDist, func(i, j int) bool {
		if st.GroupDist[i].Count != st.GroupDist[j].Count {
			return st.GroupDist[i].Count > st.GroupDist[j].Count
		}
		return st.GroupDist[i].Name < st.GroupDist[j].Name
	})

	// 站点源（订阅实际输出层）口径：概览要能看出真正会下发的条数
	for _, f := range s.ListFlats(FlatFilter{}) {
		st.FlatTotal++
		if f.EffectiveEnabled {
			st.FlatEnabled++
		}
		switch f.Status {
		case model.StatusOK:
			st.FlatOK++
		case model.StatusFail:
			st.FlatFail++
		case model.StatusChecking:
			st.FlatChecking++
		default:
			st.FlatUnknown++
		}
	}

	// 「源列表里有、仓源里没有」的量化：启用了但一条可用站点源都没有的源。
	// 概览上给个数字 + 下钻，用户不用再逐个点开找。
	own := s.flatOwnersLocked()
	for _, x := range srcs {
		if !x.Enabled || own[x.ID] > 0 {
			continue
		}
		st.NotInSub++
		switch {
		case x.Type == model.TypeUnknown:
			st.NotInSubUnknown++ // 没定型：分不清单仓多仓，系统不敢下发
		case x.Type == model.TypeMulti && len(subURLsOf(x)) == 0:
			st.NotInSubEmpty++ // 多仓但没解析出子仓地址
		}
	}
	return st
}

// subURLsOf 安全取多仓子仓列表
func subURLsOf(x model.Source) []model.SubURL {
	if x.Detail == nil {
		return nil
	}
	return x.Detail.SubURLs
}

// ReplaceAll 导入备份 replace 模式
func (s *Store) ReplaceAll(sources []model.Source) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range sources {
		if sources[i].ID == "" {
			sources[i].ID = NewID()
		}
		if sources[i].Status == "" {
			sources[i].Status = model.StatusUnknown
		}
		if sources[i].Type == "" {
			sources[i].Type = model.TypeUnknown
		}
	}
	s.data.Sources = sources
	s.resyncAllFlatsLocked() // 全量重建站点源
	return s.flush()
}

// MergeAll 导入备份 merge 模式（按 URL 去重，已存在跳过）
func (s *Store) MergeAll(sources []model.Source) (added, skipped int) {
	for _, src := range sources {
		if _, exists := s.GetByURL(src.URL); exists {
			skipped++
			continue
		}
		src.ID = ""
		if err := s.Add(&src); err == nil {
			added++
		}
	}
	return added, skipped
}
