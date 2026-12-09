package main

// 签到助手模块：WorkBuddy / TRAE 每日积分签到（多账号）。
// 数据与 Windows 版「双签到助手」exe 通用：
//   - accounts.json：{trae:{active,items:[{id,label,auto_label,state}]}, wb:{...}}
//   - history.json ：按天记录
//   - 密钥包 DSIGN-BUNDLE1：{"magic","v","data":base64(json)}
// 签到接口为纯 HTTPS POST + Bearer/Cloud-IDE-JWT，Go 标准库实现，零第三方依赖。
// 注意：Windows 客户端 DPAPI 解密/WebView 扫码无法在 NAS 上完成；
// 这些凭据请从 exe 导出密钥包后在本模块导入。

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ============ 数据模型（与 exe 一致） ============

type signinAccount struct {
	ID        string                 `json:"id"`
	Label     string                 `json:"label"`
	AutoLabel bool                   `json:"auto_label,omitempty"`
	State     map[string]interface{} `json:"state"`
}

type signinKind struct {
	Active string           `json:"active"`
	Items  []signinAccount  `json:"items"`
}

type signinAccounts struct {
	Trae signinKind `json:"trae"`
	Wb   signinKind `json:"wb"`
}

type signinResult struct {
	OK      bool   `json:"ok"`
	Code    int    `json:"code,omitempty"`
	Message string `json:"message"`
	Already bool   `json:"already,omitempty"`
}

type signinAccountResult struct {
	Label  string        `json:"label"`
	Kind   string        `json:"kind"`
	Result signinResult  `json:"result"`
	Status signinSummary `json:"status,omitempty"`
}

type signinSummary struct {
	CheckedIn   bool        `json:"checkedIn,omitempty"`
	Credits     interface{} `json:"credits,omitempty"`     // 活动累计积分（checkin-activity-status）
	Streak      interface{} `json:"streak,omitempty"`
	Balance     interface{} `json:"balance,omitempty"`     // 官网「剩余积分」余额（get-user-resource-summary 的 TotalCredits）
	BalanceNote string      `json:"balanceNote,omitempty"` // 余额查询失败原因（不影响签到）
	// Err 非空表示「状态查询失败」（令牌失效/网络问题），前端应显示查询失败而非「未签」
	Err string `json:"err,omitempty"`
}

type signinRunResult struct {
	At       string                 `json:"at"`
	Accounts []signinAccountResult  `json:"accounts"`
	OK       bool                   `json:"ok"`
	Summary  string                 `json:"summary"`
}

type signinConfig struct {
	CheckinTime string `json:"checkin_time"` // HH:MM，空表示不定时
}

type signinRuntime struct {
	mu      sync.Mutex
	dir     string
	accounts signinAccounts
	history map[string]interface{}
	cfg     signinConfig
	running bool
	lastRun signinRunResult
	// statusCache：最近一次「查状态」结果（key: kind+"\x00"+label）。
	// 与 lastRun 分开存放，使从未签到的账号也能显示线上已签/未签。
	statusCache map[string]signinSummary
	stop        chan struct{}
}

var signin *signinRuntime

// ============ 初始化与持久化 ============

func initSignin(dataDir string) {
	r := &signinRuntime{
		dir:         filepath.Join(dataDir, "signin"),
		history:     map[string]interface{}{},
		statusCache: map[string]signinSummary{},
		stop:        make(chan struct{}),
	}
	_ = os.MkdirAll(r.dir, 0o700) // 凭据目录收紧权限
	r.load()
	go r.schedulerLoop()
	signin = r
}

func (r *signinRuntime) path(name string) string { return filepath.Join(r.dir, name) }

func signinReadJSON(path string, dst interface{}) bool {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return false
	}
	return json.Unmarshal(b, dst) == nil
}

func signinWriteJSON(path string, v interface{}) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (r *signinRuntime) load() {
	_ = signinReadJSON(r.path("accounts.json"), &r.accounts)
	_ = signinReadJSON(r.path("history.json"), &r.history)
	_ = signinReadJSON(r.path("config.json"), &r.cfg)
	_ = signinReadJSON(r.path("status.json"), &r.statusCache) // 上次查到的线上状态（重启后可继续显示）
	if r.history == nil {
		r.history = map[string]interface{}{}
	}
	if r.statusCache == nil {
		r.statusCache = map[string]signinSummary{}
	}
	// 兼容修正：确保两个 kind 都有 items（nil 数组前端会渲染成 null）
	if r.accounts.Trae.Items == nil {
		r.accounts.Trae.Items = []signinAccount{}
	}
	if r.accounts.Wb.Items == nil {
		r.accounts.Wb.Items = []signinAccount{}
	}
}

// statusCachePut 安全写入状态缓存（调用方需持有 r.mu）；map 未初始化时自动建立，
// 避免绕开 load() 的路径（如测试构造）出现 nil map panic。
func (r *signinRuntime) statusCachePut(key string, sm signinSummary) {
	if r.statusCache == nil {
		r.statusCache = map[string]signinSummary{}
	}
	r.statusCache[key] = sm
}

func (r *signinRuntime) saveAccounts()    { _ = signinWriteJSON(r.path("accounts.json"), r.accounts) }
func (r *signinRuntime) saveHistory()     { _ = signinWriteJSON(r.path("history.json"), r.history) }
func (r *signinRuntime) saveConfig()      { _ = signinWriteJSON(r.path("config.json"), r.cfg) }
func (r *signinRuntime) saveStatusCache() { _ = signinWriteJSON(r.path("status.json"), r.statusCache) }

func signinNewID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "a-" + hex.EncodeToString(b)
}

func (r *signinRuntime) kindPtr(kind string) *signinKind {
	if kind == "wb" {
		return &r.accounts.Wb
	}
	return &r.accounts.Trae
}

func (r *signinRuntime) findAccount(kind, id string) *signinAccount {
	k := r.kindPtr(kind)
	for i := range k.Items {
		if k.Items[i].ID == id {
			return &k.Items[i]
		}
	}
	return nil
}

// ============ HTTP 签到接口 ============

var signinHTTPClient = &http.Client{Timeout: 20 * time.Second}

// API host 抽成变量，单测可替换为本地 mock server（不触网）。
var (
	wbAPIHost   = "https://copilot.tencent.com"
	traeAPIHost = "https://api.trae.cn"
)

func signinPost(url string, headers map[string]string, body string) (int, map[string]interface{}) {
	req, err := http.NewRequest("POST", url, bytes.NewBufferString(body))
	if err != nil {
		return -1, map[string]interface{}{"message": err.Error()}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := signinHTTPClient.Do(req)
	if err != nil {
		return -1, map[string]interface{}{"message": err.Error()}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	d := map[string]interface{}{}
	_ = json.Unmarshal(b, &d)
	return resp.StatusCode, d
}

func signinCode(d map[string]interface{}) int {
	switch v := d["code"].(type) {
	case float64:
		return int(v)
	case json.Number:
		i, _ := strconv.Atoi(v.String())
		return i
	case string:
		i, _ := strconv.Atoi(v)
		return i
	}
	return -1
}

func signinMsg(d map[string]interface{}) string {
	for _, k := range []string{"message", "msg"} {
		if s, ok := d[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func signinStateStr(st map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if s, ok := st[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// ---- WorkBuddy ----

// wbRefresh 用长效令牌换 access token（轮换链，成功后必须落盘 new_rt）。
func wbRefresh(st map[string]interface{}) (string, signinResult) {
	rt := signinStateStr(st, "refresh_token", "refreshToken")
	if rt == "" {
		return "", signinResult{Message: "未配置令牌：请在 Windows 版导出密钥包导入，或粘贴令牌"}
	}
	status, d := signinPost(wbAPIHost+"/v2/plugin/auth/token/refresh", map[string]string{
		"Content-Type":          "application/json",
		"X-Refresh-Token":       rt,
		"X-Auth-Refresh-Source": "plugin",
		"X-Domain":              "copilot.tencent.com",
	}, "{}")
	// 业务错误码优先于 HTTP 状态：服务端撤销令牌时返回 HTTP 401 + body code 12153，
	// 必须先看 code，否则会把「凭据被撤销」误报成笼统的 HTTP 401。
	code := signinCode(d)
	msg := signinMsg(d)
	lower := strings.ToLower(msg)
	revoked := code == 12153 || strings.Contains(lower, "revoked") || strings.Contains(lower, "invalid_grant")
	if revoked {
		return "", signinResult{Code: code, Message: "登录凭据已被服务端撤销：仅用凭据提取器重新导出无效（它只读缓存、不会换新令牌），必须在 Windows 版双签到助手里重新登录该账号，再导出密钥包导入"}
	}
	if status != 200 && status != 400 {
		return "", signinResult{Code: code, Message: fmt.Sprintf("长效令牌续期失败（HTTP %d）%s", status, msg)}
	}
	if code != 0 {
		return "", signinResult{Code: code, Message: "长效令牌续期失败：" + msg}
	}
	nd, _ := d["data"].(map[string]interface{})
	at, _ := nd["accessToken"].(string)
	if at == "" {
		return "", signinResult{Message: "续期响应缺少 accessToken"}
	}
	if nrt, ok := nd["refreshToken"].(string); ok && nrt != "" {
		st["refresh_token"] = nrt // 轮换链：新 rt 立即落盘，旧值已作废
	}
	return at, signinResult{OK: true, Message: "已登录(长效令牌)"}
}

// wbToken 取现有 access token（不额外发验证请求，避免每次签到多发一轮）。
func wbToken(st map[string]interface{}) string {
	return signinStateStr(st, "access_token", "token")
}

func wbAuthHeaders(st map[string]interface{}, token string) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
		"X-User-Id":     signinStateStr(st, "uid"),
		"X-Domain":      signinStateStr(st, "domain"),
	}
	return h
}

// wbStatusRaw 用指定 token 查询活动状态（纯查询，不续期）。
func wbStatusRaw(st map[string]interface{}, token string) signinSummary {
	s := signinSummary{}
	status, d := signinPost(wbAPIHost+"/v2/billing/meter/checkin-activity-status", wbAuthHeaders(st, token), "{}")
	if status != 200 || signinCode(d) != 0 {
		// 标记为「查询失败」，避免把令牌失效显示成「今日未签」
		if status == 401 || status == 403 {
			s.Err = "登录已失效，需重新登录"
		} else {
			s.Err = fmt.Sprintf("查询失败（HTTP %d）", status)
		}
		return s
	}
	data, _ := d["data"].(map[string]interface{})
	if data == nil {
		data = d
	}
	for _, k := range []string{"today_checked_in", "checked_in", "is_checked_in"} {
		if v, ok := data[k]; ok {
			s.CheckedIn = v == true
			break
		}
	}
	for _, k := range []string{"total_credits", "credits", "credit_balance", "available_credits", "balance"} {
		if v, ok := data[k]; ok {
			s.Credits = v
			break
		}
	}
	for _, k := range []string{"streak_days", "continuous_days", "streak"} {
		if v, ok := data[k]; ok {
			s.Streak = v
			break
		}
	}
	return s
}

// wbCreditBalance 查官网「剩余积分」余额（与签到活动累计积分是两套数据）。
// TotalCredits 带小数、随模型调用消耗；需浏览器风格请求头，缺 Origin/Referer 会 403。
func wbCreditBalance(token string) (interface{}, string) {
	if token == "" {
		return nil, ""
	}
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
	last := ""
	for _, host := range []string{"https://www.workbuddy.cn", "https://www.codebuddy.cn", "https://copilot.tencent.com"} {
		status, d := signinPost(host+"/billing/meter/get-user-resource-summary", map[string]string{
			"Content-Type":      "application/json",
			"Accept":            "application/json, text/plain, */*",
			"Origin":            "https://www.workbuddy.cn",
			"Referer":           "https://www.workbuddy.cn/profile/plans-usage",
			"User-Agent":        ua,
			"Accept-Language":   "zh-CN,zh;q=0.9",
			"X-Client-Platform": "web",
			"X-Domain":          "www.workbuddy.cn",
			"Authorization":     "Bearer " + token,
		}, "{}")
		if status != 200 || signinCode(d) != 0 {
			last = fmt.Sprintf("HTTP %d code %d", status, signinCode(d))
			continue
		}
		data, _ := d["data"].(map[string]interface{})
		if data == nil {
			last = "响应缺少 data"
			continue
		}
		if v, ok := data["TotalCredits"]; ok {
			return v, ""
		}
		// 兜底：Packages[].CycleRemainCapacity 求和
		if packs, ok := data["Packages"].([]interface{}); ok && len(packs) > 0 {
			sum := 0.0
			got := false
			for _, p := range packs {
				if pm, ok := p.(map[string]interface{}); ok {
					if f, ok := pm["CycleRemainCapacity"].(float64); ok {
						sum += f
						got = true
					}
				}
			}
			if got {
				return sum, ""
			}
		}
		last = "响应缺少 TotalCredits"
	}
	return nil, last
}

// wbStatus 查状态：有 token 直接查；查不到且有长效令牌则续期重试一次。
func wbStatus(st map[string]interface{}) signinSummary {
	tok := wbToken(st)
	var s signinSummary
	if tok != "" {
		s = wbStatusRaw(st, tok)
	}
	if s.Credits == nil && !s.CheckedIn {
		if next, lr := wbRefresh(st); lr.OK {
			tok = next
			s = wbStatusRaw(st, tok)
		}
	}
	// 附官网剩余积分余额（失败不影响签到状态展示）
	if tok != "" {
		s.Balance, s.BalanceNote = wbCreditBalance(tok)
	}
	return s
}

// wbCheckin 签到：优先用现有 token；失败且有长效令牌时续期重试一次（对齐 exe 行为）。
func wbCheckin(st map[string]interface{}) (signinResult, signinSummary) {
	doCheckin := func(token string) (signinResult, bool) {
		status, d := signinPost(wbAPIHost+"/v2/billing/meter/daily-checkin", wbAuthHeaders(st, token), "{}")
		code := signinCode(d)
		res := signinResult{OK: code == 0 || code == 10001, Code: code, Already: code == 10001}
		// 401/令牌失效类错误才触发续期；签到成功或今日已签直接返回
		retry := !res.OK && (status == 401 || code == 12153 || code == 1001 || code == 1002 || code == 401 || code == 403)
		// 文案归一化：成功/已签用统一中文，避免各平台返回的原文不一致（success / 今天已签到…）
		if res.OK {
			if res.Already {
				res.Message = "今日已签，明天再来"
			} else {
				res.Message = "签到成功"
			}
		} else if m := signinMsg(d); m != "" {
			res.Message = m
		} else {
			res.Message = fmt.Sprintf("签到失败（HTTP %d, code %d）", status, code)
		}
		return res, retry
	}
	if tok := wbToken(st); tok != "" {
		if res, retry := doCheckin(tok); !retry {
			return res, wbStatusRaw(st, tok)
		}
	}
	if next, lr := wbRefresh(st); lr.OK {
		res, _ := doCheckin(next)
		return res, wbStatusRaw(st, next)
	} else {
		// 续期失败必须把真实原因透传给用户（例如长效令牌被服务端撤销），
		// 不能再用失效 token 重复签到——那样只会显示笼统的「签到失败」，掩盖根因。
		sm := wbStatusRaw(st, wbToken(st))
		if sm.Err == "" {
			sm.Err = lr.Message
		}
		return lr, sm
	}
}

// ---- TRAE ----

func traeHeaders(st map[string]interface{}) map[string]string {
	h := map[string]string{
		"Authorization": "Cloud-IDE-JWT " + signinStateStr(st, "token"),
		"X-User-Region": "CN",
		"User-Agent":    "Trae/1.107.1",
		"Content-Type":  "application/json",
		"x-device-type": "Linux",
		"x-os-version":  "fnOS",
		"x-app-version": "1.107.1",
	}
	if did := signinStateStr(st, "deviceId"); did != "" {
		h["x-device-id"] = did
	}
	return h
}

func traeStatus(st map[string]interface{}) signinSummary {
	status, d := signinPost(traeAPIHost+"/trae/api/v2/ug/checkin_credits/status", traeHeaders(st), `{"req_source":1}`)
	s := signinSummary{}
	if status >= 400 || status < 0 {
		if status == 401 || status == 403 {
			s.Err = "登录已失效，需重新登录"
		} else if status < 0 {
			s.Err = "网络错误"
		} else {
			s.Err = fmt.Sprintf("查询失败（HTTP %d）", status)
		}
		return s
	}
	data, _ := d["data"].(map[string]interface{})
	if data == nil {
		data = d
	}
	if v, ok := data["checked_in"]; ok {
		s.CheckedIn = v == true
	}
	if v, ok := data["credits"]; ok {
		s.Credits = v
	}
	_ = signinCode(d)
	// 附积分余额（额度明细），与「活动积分」区分
	s.Balance, s.BalanceNote = traeCreditBalance(st)
	return s
}

// traeCreditBalance 查 TRAE 积分余额（额度）：
// 优先 usage_summary(total_amount-consumed_amount)，兜底 user_entitlement_pack_list 求和。
func traeCreditBalance(st map[string]interface{}) (interface{}, string) {
	status, d := signinPost(traeAPIHost+"/trae/api/v2/pay/user_current_entitlement_list", traeHeaders(st), `{"require_usage":true}`)
	if status < 0 {
		return nil, "网络错误"
	}
	if status >= 400 {
		return nil, fmt.Sprintf("HTTP %d", status)
	}
	root, _ := d["data"].(map[string]interface{})
	if root == nil {
		root = d
	}
	// usage_summary：总额度 - 已用
	if us, ok := root["usage_summary"].(map[string]interface{}); ok {
		total, _ := us["total_amount"].(float64)
		used, _ := us["consumed_amount"].(float64)
		if total > 0 {
			return round2(total - used), ""
		}
	}
	// 兜底：各套餐额度 - 已用
	if packs, ok := root["user_entitlement_pack_list"].([]interface{}); ok {
		sum := 0.0
		found := false
		for _, p := range packs {
			pm, ok := p.(map[string]interface{})
			if !ok {
				continue
			}
			base, _ := pm["entitlement_base_info"].(map[string]interface{})
			quota, _ := base["quota"].(map[string]interface{})
			limit, _ := quota["credits_limit"].(float64)
			usage, _ := pm["usage"].(map[string]interface{})
			used, _ := usage["credits_amount"].(float64)
			if limit > 0 {
				found = true
				if limit-used > 0 {
					sum += limit - used
				}
			}
		}
		if found {
			return round2(sum), ""
		}
	}
	return nil, "响应缺少额度数据"
}

func round2(v float64) float64 {
	return float64(int(v*100+0.5)) / 100
}

// traeRefresh 用 refreshToken 换新 token（旧端点；轮换链，成功后必须落盘新值）。
// signECDSAP256PEM 用 PEM 私钥（PKCS#8 或 SEC1）对 data 做 SHA-256 + ECDSA P-256 签名，
// 返回 base64(DER)，低 s 归一化（与 TRAE 桌面客户端一致）。
func signECDSAP256PEM(pemStr string, data []byte) (string, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return "", fmt.Errorf("私钥 PEM 解析失败")
	}
	var priv *ecdsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if e, ok := k.(*ecdsa.PrivateKey); ok {
			priv = e
		}
	}
	if priv == nil {
		if k, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
			priv = k
		}
	}
	if priv == nil {
		return "", fmt.Errorf("不支持的私钥格式")
	}
	h := sha256.Sum256(data)
	r, s, err := ecdsa.Sign(rand.Reader, priv, h[:])
	if err != nil {
		return "", err
	}
	// 低 s 归一化（secp256r1 阶 n）
	n := priv.Curve.Params().N
	half := new(big.Int).Rsh(n, 1)
	if s.Cmp(half) > 0 {
		s = new(big.Int).Sub(n, s)
	}
	der, err := asn1.Marshal(struct{ R, S *big.Int }{r, s})
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(der), nil
}

// signinHasDeviceKeys 判断 TRAE 账号是否具备自动续签所需的设备密钥。
func signinHasDeviceKeys(st map[string]interface{}) bool {
	keys, _ := st["deviceKeys"].(map[string]interface{})
	if keys == nil {
		return false
	}
	return str(keys["privateKeyPem"]) != "" && str(keys["publicKeyPem"]) != ""
}

// traeDeviceProof 生成新版续期所需设备证明（canonical: METHOD\nPATH\nCLIENTID\nRT\nTS\nNONCE）。
func traeDeviceProof(st map[string]interface{}, path, clientID, pcode string, rt string) (map[string]interface{}, map[string]interface{}, error) {
	keys, _ := st["deviceKeys"].(map[string]interface{})
	if keys == nil {
		return nil, nil, fmt.Errorf("该账号未保存设备密钥，无法自动续签；请在 Windows 版用客户端登录后重新导出密钥包并导入")
	}
	privPEM := str(keys["privateKeyPem"])
	pubPEM := str(keys["publicKeyPem"])
	if privPEM == "" || pubPEM == "" {
		return nil, nil, fmt.Errorf("设备密钥不完整（缺私钥或公钥），请重新从 Windows 版导出密钥包导入")
	}
	ts := time.Now().Unix()
	nonceBytes := make([]byte, 16)
	_, _ = rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)
	canonical := strings.Join([]string{"POST", path, clientID, rt, strconv.FormatInt(ts, 10), nonce}, "\n")
	sig, err := signECDSAP256PEM(privPEM, []byte(canonical))
	if err != nil {
		return nil, nil, err
	}
	proof := map[string]interface{}{"Timestamp": ts, "Nonce": nonce, "Signature": sig}
	info := map[string]interface{}{
		"DeviceID":        str(keys["deviceId"]),
		"MachineID":       str(keys["machineId"]),
		"PlatformCode":    pcode,
		"DeviceType":      "PC",
		"DeviceName":      "PC",
		"ClientVersion":   "1.107.1",
		"DevicePublicKey": pubPEM,
		"DeviceBrand":     "",
		"DeviceCPU":       "",
		"OSInfo":          "Linux",
		"OSVersion":       "fnOS",
	}
	return proof, info, nil
}

// traeRefresh 续期：优先新版端点（ECDSA 设备证明），失败退回旧端点。
func traeRefresh(st map[string]interface{}) (string, signinResult) {
	rt := signinStateStr(st, "refreshToken", "refresh_token")
	if rt == "" {
		return "", signinResult{Message: "未配置 refreshToken"}
	}
	path := "/trae/api/v3/oauth/ExchangeToken"
	// 新版：ClientID/PlatformCode 组合（10101/20403 表示需换组合重试）
	combos := []struct{ cid, pcode string }{
		{"ono9krqynydwx5", "IDE_PC"},
		{"en1oxy7wnw8j9n", "IDE_PC"},
		{"en1oxy7wnw8j9n", "SOLO_PC"},
	}
	var lastMsg string
	for _, c := range combos {
		proof, info, err := traeDeviceProof(st, path, c.cid, c.pcode, rt)
		if err != nil {
			lastMsg = err.Error()
			break // 设备密钥问题换组合也没用，直接退旧端点
		}
		body, _ := json.Marshal(map[string]interface{}{
			"ClientID": c.cid, "ClientSecret": "", "RefreshToken": rt,
			"DeviceInfo": info, "DeviceProof": proof, "IDEVersion": "1.107.1",
		})
		status, d := signinPost(traeAPIHost+path, map[string]string{
			"Content-Type": "application/json", "x-cloudide-token": "",
		}, string(body))
		if status >= 0 && status < 400 {
			if result, ok := d["Result"].(map[string]interface{}); ok {
				if tok, _ := result["Token"].(string); tok != "" {
					if nrt, _ := result["RefreshToken"].(string); nrt != "" {
						st["refreshToken"] = nrt
					}
					return tok, signinResult{OK: true, Message: "已续期"}
				}
			}
		}
		lastMsg = fmt.Sprintf("HTTP %d code %d %s", status, signinCode(d), signinMsg(d))
		raw, _ := json.Marshal(d)
		if !strings.Contains(string(raw), "10101") && !strings.Contains(string(raw), "20403") {
			break // 非「需换组合」类错误，不必重试
		}
	}
	// 旧端点兜底
	body, _ := json.Marshal(map[string]string{
		"ClientID": "en1oxy7wnw8j9n", "RefreshToken": rt, "ClientSecret": "-", "UserID": "",
	})
	status, d := signinPost("https://api.trae.com.cn/cloudide/api/v3/trae/oauth/ExchangeToken", map[string]string{
		"Content-Type": "application/json", "Accept": "application/json", "User-Agent": "Trae/1.107.1",
	}, string(body))
	if status < 0 || status >= 400 {
		return "", signinResult{Message: fmt.Sprintf("TRAE 续期失败：%s；旧端点 HTTP %d %s", lastMsg, status, signinMsg(d))}
	}
	result, _ := d["Result"].(map[string]interface{})
	tok, _ := result["Token"].(string)
	nrt, _ := result["RefreshToken"].(string)
	if tok == "" {
		return "", signinResult{Message: "TRAE 续期响应缺少 Token：" + lastMsg}
	}
	if nrt != "" {
		st["refreshToken"] = nrt
	}
	return tok, signinResult{OK: true, Message: "已续期(旧端点)"}
}

func traeCheckin(st map[string]interface{}) (signinResult, signinSummary) {
	doClaim := func() (signinResult, bool) {
		status, d := signinPost(traeAPIHost+"/trae/api/v2/ug/checkin_credits/claim", traeHeaders(st), `{"req_source":1}`)
		code := signinCode(d)
		res := signinResult{
			OK:      status < 400 && status > 0 && (code == 0 || code == 9004 || code == 9095),
			Code:    code,
			Already: code == 9004 || code == 9095,
		}
		retry := !res.OK && (code == 1001 || code == 1002 || code == 401 || code == 403 || status == 401)
		// 文案归一化：与 WorkBuddy 保持一致（success → 签到成功）
		if res.OK {
			if res.Already {
				res.Message = "今日已签，明天再来"
			} else {
				res.Message = "签到成功"
			}
		} else if m := signinMsg(d); m != "" {
			res.Message = m
		} else {
			res.Message = fmt.Sprintf("签到失败（HTTP %d, code %d）", status, code)
		}
		return res, retry
	}
	res, retry := doClaim()
	if retry {
		if next, lr := traeRefresh(st); lr.OK {
			st["token"] = next
			res, _ = doClaim()
		} else {
			res.Message += "；" + lr.Message
		}
	}
	return res, traeStatus(st)
}

// ============ API handlers ============

// buildListPayload 组装列表响应（调用方需持有 r.mu）。状态来源优先级：
// statusCache（最近一次查状态，含从未签到过的账号）→ lastRun（上次签到结果）。
func (r *signinRuntime) buildListPayload() map[string]interface{} {
	mask := func(kind string, k signinKind) []map[string]interface{} {
		out := []map[string]interface{}{}
		for _, it := range k.Items {
			st := it.State
			logged := false
			for _, kk := range []string{"token", "access_token", "refresh_token", "refreshToken"} {
				if signinStateStr(st, kk) != "" {
					logged = true
					break
				}
			}
			key := kind + "\x00" + it.Label
			row := map[string]interface{}{
				"id": it.ID, "label": it.Label, "autoLabel": it.AutoLabel,
				"logged": logged, "nickname": signinStateStr(st, "nickname", "nick"),
			}
			// TRAE：是否具备自动续签所需的设备密钥（只回布尔，不泄露密钥内容）
			if kind == "trae" {
				row["hasDeviceKeys"] = signinHasDeviceKeys(st)
			}
			// 状态：先看查状态缓存，再看上次签到结果
			if sm, ok := r.statusCache[key]; ok {
				if sm.Err != "" {
					row["statusErr"] = sm.Err
				} else {
					row["checkedIn"] = sm.CheckedIn
				}
				if sm.Credits != nil {
					row["credits"] = sm.Credits
				}
				if sm.Balance != nil {
					row["balance"] = sm.Balance
				}
			} else {
				for _, a := range r.lastRun.Accounts {
					if a.Kind == kind && a.Label == it.Label {
						row["checkedIn"] = a.Result.OK || a.Status.CheckedIn
						if a.Status.Credits != nil {
							row["credits"] = a.Status.Credits
						}
						if a.Status.Balance != nil {
							row["balance"] = a.Status.Balance
						}
						break
					}
				}
			}
			out = append(out, row)
		}
		return out
	}
	return map[string]interface{}{
		"trae":    map[string]interface{}{"active": r.accounts.Trae.Active, "items": mask("trae", r.accounts.Trae)},
		"wb":      map[string]interface{}{"active": r.accounts.Wb.Active, "items": mask("wb", r.accounts.Wb)},
		"history": r.history, "config": r.cfg, "lastRun": r.lastRun, "running": r.running,
	}
}

// GET /api/signin/list
func (r *signinRuntime) handleList(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ok(w, r.buildListPayload())
}

// POST /api/signin/statusall 批量查询所有账号线上状态（进页面/点「刷新」时调用）。
// 结果写入 statusCache 并落盘（不受是否签到过影响），随后直接返回完整列表，前端无需二次请求。
func (r *signinRuntime) handleStatusAll(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	trae := append([]signinAccount{}, r.accounts.Trae.Items...)
	wb := append([]signinAccount{}, r.accounts.Wb.Items...)
	r.mu.Unlock()

	// 并发查询各账号（串行时多账号会明显慢），结果按 index 回填
	type qr struct {
		kind string
		idx  int
		sm   signinSummary
	}
	type job struct {
		kind string
		idx  int
		st   map[string]interface{}
	}
	jobs := []job{}
	for i := range wb {
		if signinStateStr(wb[i].State, "access_token", "token", "refresh_token", "refreshToken") != "" {
			jobs = append(jobs, job{"wb", i, wb[i].State})
		}
	}
	for i := range trae {
		if signinStateStr(trae[i].State, "token") != "" {
			jobs = append(jobs, job{"trae", i, trae[i].State})
		}
	}
	ch := make(chan qr, len(jobs))
	for _, j := range jobs {
		go func(j job) {
			var sm signinSummary
			if j.kind == "wb" {
				sm = wbStatus(j.st)
			} else {
				sm = traeStatus(j.st)
			}
			ch <- qr{j.kind, j.idx, sm}
		}(j)
	}

	r.mu.Lock()
	for range jobs {
		got := <-ch
		var label string
		if got.kind == "wb" {
			label = wb[got.idx].Label
			if acc := r.findAccount("wb", wb[got.idx].ID); acc != nil {
				acc.State = wb[got.idx].State // 回写轮换令牌
			}
		} else {
			label = trae[got.idx].Label
			if acc := r.findAccount("trae", trae[got.idx].ID); acc != nil {
				acc.State = trae[got.idx].State
			}
		}
		r.statusCachePut(got.kind+"\x00"+label, got.sm)
	}
	r.saveAccounts()
	r.saveStatusCache()
	payload := r.buildListPayload()
	r.mu.Unlock()
	ok(w, payload)
}

func boolMsg(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

// POST /api/signin/log/clear 清空签到记录（历史 + 最近结果）
func (r *signinRuntime) handleLogClear(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.history = map[string]interface{}{}
	r.lastRun = signinRunResult{}
	r.statusCache = map[string]signinSummary{} // 日志清空，状态缓存一并清掉（点刷新可重新查）
	_ = signinWriteJSON(r.path("history.json"), r.history)
	r.saveStatusCache()
	ok(w, map[string]interface{}{"ok": true})
}

func signinBody(r *http.Request) map[string]interface{} {
	d := map[string]interface{}{}
	_ = json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&d)
	return d
}

// POST /api/signin/account/save {kind,id?,label,state?}
func (r *signinRuntime) handleAccountSave(w http.ResponseWriter, req *http.Request) {
	d := signinBody(req)
	kind := str(d["kind"])
	if kind != "trae" && kind != "wb" {
		fail(w, http.StatusBadRequest, "未知平台"); return
	}
	label := strings.TrimSpace(str(d["label"]))
	if label == "" {
		fail(w, http.StatusBadRequest, "账号名称不能为空"); return
	}
	k := r.kindPtr(kind)
	r.mu.Lock()
	defer r.mu.Unlock()
	id := str(d["id"])
	if id != "" {
		acc := r.findAccount(kind, id)
		if acc == nil {
			fail(w, http.StatusBadRequest, "账号不存在"); return
		}
		acc.Label = label
		acc.AutoLabel = false // 手动命名后不被登录昵称覆盖
		if st, ok := d["state"].(map[string]interface{}); ok {
			for key, val := range extractState(st) {
				acc.State[key] = val
			}
		}
	} else {
		st := map[string]interface{}{}
		if m, ok := d["state"].(map[string]interface{}); ok {
			st = extractState(m)
		}
		k.Items = append(k.Items, signinAccount{ID: signinNewID(), Label: label, AutoLabel: true, State: st})
		if k.Active == "" {
			k.Active = k.Items[0].ID
		}
	}
	r.saveAccounts()
	ok(w, map[string]interface{}{"ok": true})
}

// POST /api/signin/account/del {kind,id}
func (r *signinRuntime) handleAccountDel(w http.ResponseWriter, req *http.Request) {
	d := signinBody(req)
	kind, id := str(d["kind"]), str(d["id"])
	r.mu.Lock()
	defer r.mu.Unlock()
	k := r.kindPtr(kind)
	items := []signinAccount{}
	for _, it := range k.Items {
		if it.ID != id {
			items = append(items, it)
		}
	}
	if len(items) == len(k.Items) {
		fail(w, http.StatusBadRequest, "账号不存在"); return
	}
	// 一并清掉该账号的状态缓存，避免同名新账号继承旧状态
	for _, it := range k.Items {
		if it.ID == id {
			delete(r.statusCache, kind+"\x00"+it.Label)
		}
	}
	k.Items = items
	if k.Active == id {
		k.Active = ""
		if len(items) > 0 {
			k.Active = items[0].ID
		}
	}
	r.saveAccounts()
	r.saveStatusCache()
	ok(w, map[string]interface{}{"ok": true})
}

// POST /api/signin/config {checkin_time}
func (r *signinRuntime) handleConfig(w http.ResponseWriter, req *http.Request) {
	d := signinBody(req)
	t := strings.TrimSpace(str(d["checkin_time"]))
	if t != "" {
		parts := strings.Split(t, ":")
		if len(parts) != 2 {
			fail(w, http.StatusBadRequest, "时间格式应为 HH:MM"); return
		}
		h, e1 := strconv.Atoi(parts[0])
		m, e2 := strconv.Atoi(parts[1])
		if e1 != nil || e2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			fail(w, http.StatusBadRequest, "时间格式应为 HH:MM"); return
		}
		t = fmt.Sprintf("%02d:%02d", h, m)
	}
	r.mu.Lock()
	r.cfg.CheckinTime = t
	r.saveConfig()
	r.mu.Unlock()
	ok(w, map[string]interface{}{"ok": true, "checkin_time": t})
}

// 执行签到（不持有 mu 调外网；先复制账号再并发安全回写）
func (r *signinRuntime) runOnce() signinRunResult {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return signinRunResult{At: time.Now().Format("2006-01-02 15:04:05"), Summary: "签到进行中", OK: false}
	}
	r.running = true
	accounts := append([]signinAccount{}, r.accounts.Trae.Items...)
	wbAccounts := append([]signinAccount{}, r.accounts.Wb.Items...)
	r.mu.Unlock()

	res := signinRunResult{At: time.Now().Format("2006-01-02 15:04:05"), Accounts: []signinAccountResult{}, OK: true}
	allOK := true
	for i := range accounts {
		st := accounts[i].State
		if signinStateStr(st, "token") == "" {
			continue
		}
		rr, sm := traeCheckin(st)
		accounts[i].State = st
		res.Accounts = append(res.Accounts, signinAccountResult{Label: accounts[i].Label, Kind: "trae", Result: rr, Status: sm})
		if !rr.OK {
			allOK = false
		}
	}
	for i := range wbAccounts {
		st := wbAccounts[i].State
		rr, sm := wbCheckin(st)
		wbAccounts[i].State = st
		res.Accounts = append(res.Accounts, signinAccountResult{Label: wbAccounts[i].Label, Kind: "wb", Result: rr, Status: sm})
		if !rr.OK {
			allOK = false
		}
	}
	res.OK = allOK && len(res.Accounts) > 0
	if len(res.Accounts) == 0 {
		res.Summary = "没有已配置的账号"
	} else if allOK {
		res.Summary = fmt.Sprintf("%d 个账号签到完成", len(res.Accounts))
	} else {
		bad := 0
		for _, a := range res.Accounts {
			if !a.Result.OK {
				bad++
			}
		}
		res.Summary = fmt.Sprintf("%d 个账号签到，%d 个失败", len(res.Accounts), bad)
	}

	// 回写轮换后的 token + 历史
	r.mu.Lock()
	for i := range accounts {
		if acc := r.findAccount("trae", accounts[i].ID); acc != nil {
			acc.State = accounts[i].State
		}
	}
	for i := range wbAccounts {
		if acc := r.findAccount("wb", wbAccounts[i].ID); acc != nil {
			acc.State = wbAccounts[i].State
		}
	}
	r.saveAccounts()
	day := time.Now().Format("2006-01-02")
	row := map[string]interface{}{"at": res.At, "ok": res.OK, "summary": res.Summary, "accounts": res.Accounts}
	r.history[day] = row
	// 只留最近 60 天
	keys := []string{}
	for k := range r.history {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i := 0; i < len(keys)-60; i++ {
		delete(r.history, keys[i])
	}
	r.saveHistory()
	// 签到结果同步进状态缓存，使列表立即反映最新「线上已签」与余额
	for _, a := range res.Accounts {
		sm := a.Status
		if sm.CheckedIn || a.Result.OK {
			sm.CheckedIn = true
		}
		r.statusCachePut(a.Kind+"\x00"+a.Label, sm)
	}
	r.saveStatusCache()
	r.lastRun = res
	r.running = false
	r.mu.Unlock()
	return res
}

// POST /api/signin/run
func (r *signinRuntime) handleRun(w http.ResponseWriter, req *http.Request) {
	ok(w, map[string]interface{}{"result": r.runOnce()})
}

// GET /api/signin/status 单账号查状态/积分（kind+id）
func (r *signinRuntime) handleStatus(w http.ResponseWriter, req *http.Request) {
	kind := req.URL.Query().Get("kind")
	id := req.URL.Query().Get("id")
	r.mu.Lock()
	acc := r.findAccount(kind, id)
	if acc == nil {
		r.mu.Unlock()
		fail(w, http.StatusBadRequest, "账号不存在"); return
	}
	st := map[string]interface{}{}
	for k, v := range acc.State {
		st[k] = v
	}
	r.mu.Unlock()
	var sm signinSummary
	if kind == "wb" {
		sm = wbStatus(st)
	} else {
		sm = traeStatus(st)
	}
	if st["refresh_token"] != nil {
		r.mu.Lock()
		if acc := r.findAccount(kind, id); acc != nil {
			acc.State["refresh_token"] = st["refresh_token"]
			r.saveAccounts()
		}
		r.mu.Unlock()
	}
	ok(w, map[string]interface{}{"status": sm})
}

// ============ 导入导出（与 exe 通用） ============

const signinBundleMagic = "DSIGN-BUNDLE1"

// POST /api/signin/import {content: "json文本"} —— 同时支持账号库 accounts.json 与密钥包
func (r *signinRuntime) handleImport(w http.ResponseWriter, req *http.Request) {
	d := signinBody(req)
	content := strings.TrimSpace(str(d["content"]))
	if content == "" {
		fail(w, http.StatusBadRequest, "文件内容为空"); return
	}
	var raw map[string]interface{}
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		fail(w, http.StatusBadRequest, "不是有效的 JSON："+err.Error()); return
	}
	added := 0
	if str(raw["magic"]) == signinBundleMagic {
		blob, err := base64.StdEncoding.DecodeString(str(raw["data"]))
		if err != nil {
			fail(w, http.StatusBadRequest, "密钥包数据损坏："+err.Error()); return
		}
		payload := map[string]interface{}{}
		if err := json.Unmarshal(blob, &payload); err != nil {
			fail(w, http.StatusBadRequest, "密钥包内容损坏："+err.Error()); return
		}
		added = r.mergePayload(payload)
	} else {
		// 直接是 accounts.json（{"trae":{"items":...},"wb":{...}}）
		added = r.mergePayload(raw)
	}
	if added == 0 {
		fail(w, http.StatusBadRequest, "文件里没有可导入的账号"); return
	}
	ok(w, map[string]interface{}{"ok": true, "added": added, "message": fmt.Sprintf("已导入 %d 个账号", added)})
}

// mergePayload 兼容多种输入：
//   - exe 密钥包 payload：accounts.{trae,wb}[] / trae{} / wb{} / config{}
//   - accounts.json：trae/wb 为 {active,items}
//   - 凭据提取器单平台导出：顶层 workbuddy / trae（字段 refreshToken、token 等）
func (r *signinRuntime) mergePayload(payload map[string]interface{}) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	// 「凭据提取器」导出的 WorkBuddy JSON 顶层键是 workbuddy（不是 wb），归一到 wb
	if _, hasWB := payload["wb"]; !hasWB {
		if wd, ok := payload["workbuddy"]; ok && wd != nil {
			payload["wb"] = wd
		}
	}
	added := 0
	// 先处理多账号 accounts（v3，完整）。exe 的密钥包会同时带顶层 trae/wb（当前账号）
	// 和 accounts（全部账号），两者是同一账号 → 必须先处理 accounts，顶层只做兜底。
	accCount := map[string]int{}
	if accs, ok := payload["accounts"].(map[string]interface{}); ok {
		for _, kind := range []string{"trae", "wb"} {
			items, _ := accs[kind].([]interface{})
			for _, rawItem := range items {
				item, ok := rawItem.(map[string]interface{})
				if !ok {
					continue
				}
				var st map[string]interface{}
				if m, ok := item["state"].(map[string]interface{}); ok {
					st = extractState(m)
				} else {
					st = map[string]interface{}{}
				}
				if signinStateStr(st, "token", "access_token", "refresh_token", "refreshToken") == "" {
					continue
				}
				label := str(item["label"])
				if label == "" {
					label = "账号"
				}
				if r.mergeState(kind, label, st) {
					added++
				}
				accCount[kind]++
			}
		}
	}
	// 顶层 trae/wb：仅当该平台在 accounts 里没有任何账号时兜底，避免与 accounts 重复。
	// 兼容两种形态：
	//   ① v2 单账号 state（密钥包 payload：{token,...}）
	//   ② accounts.json 账号库（{active, items:[{label,state}]}）——直接导入账号库时
	for _, kind := range []string{"trae", "wb"} {
		if accCount[kind] > 0 {
			continue
		}
		obj, ok := payload[kind].(map[string]interface{})
		if !ok {
			continue
		}
		if items, isLib := obj["items"].([]interface{}); isLib {
			// accounts.json 形态：逐个 item 导入
			for _, rawItem := range items {
				item, ok := rawItem.(map[string]interface{})
				if !ok {
					continue
				}
				m, _ := item["state"].(map[string]interface{})
				st := extractState(m)
				if signinStateStr(st, "token", "access_token", "refresh_token", "refreshToken") == "" {
					continue
				}
				label := str(item["label"])
				if label == "" {
					label = "账号"
				}
				if r.mergeState(kind, label, st) {
					added++
				}
			}
			continue
		}
		// v2 单账号 state 形态
		st := extractState(obj)
		if signinStateStr(st, "token", "access_token", "refresh_token", "refreshToken") != "" {
			if r.mergeState(kind, "账号 1", st) {
				added++
			}
		}
	}
	if cfg, ok := payload["config"].(map[string]interface{}); ok {
		if t := str(cfg["checkin_time"]); t != "" {
			r.cfg.CheckinTime = t
			r.saveConfig()
		}
	}
	r.saveAccounts()
	return added
}

// extractState 从 exe 的 state 对象提取可保存字段：
// 保留非空字符串，并保留 deviceKeys（TRAE 设备私钥/公钥/设备号，续期必需）。
// 其余字段（时间戳等）丢弃即可，不影响签到与续期。
func extractState(obj map[string]interface{}) map[string]interface{} {
	st := map[string]interface{}{}
	for k, v := range obj {
		switch vv := v.(type) {
		case string:
			if strings.TrimSpace(vv) != "" {
				st[k] = vv
			}
		case map[string]interface{}:
			if k == "deviceKeys" {
				st[k] = vv
			}
		}
	}
	return st
}

// mergeState 按 label 合并（同名覆盖登录态，不同名新增账号）
func (r *signinRuntime) mergeState(kind, label string, st map[string]interface{}) bool {
	k := r.kindPtr(kind)
	for i := range k.Items {
		if k.Items[i].Label == label {
			for key, val := range st {
				k.Items[i].State[key] = val
			}
			return true
		}
	}
	k.Items = append(k.Items, signinAccount{ID: signinNewID(), Label: label, AutoLabel: false, State: st})
	if k.Active == "" {
		k.Active = k.Items[len(k.Items)-1].ID
	}
	return true
}

// GET /api/signin/export?type=accounts|bundle
func (r *signinRuntime) handleExport(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	typ := req.URL.Query().Get("type")
	if typ == "bundle" {
		// accounts 必须与 exe 的 DSIGN-BUNDLE1 v3 完全一致：{trae:[{id,label,state}], wb:[...]}
		accountsBundle := map[string]interface{}{}
		for _, kind := range []string{"trae", "wb"} {
			items := []map[string]interface{}{}
			k := r.kindPtr(kind)
			for _, a := range k.Items {
				if signinStateStr(a.State, "token", "access_token", "refresh_token", "refreshToken") == "" {
					continue
				}
				items = append(items, map[string]interface{}{"id": a.ID, "label": a.Label, "state": a.State})
			}
			if len(items) > 0 {
				accountsBundle[kind] = items
			}
		}
		payload := map[string]interface{}{
			"trae": map[string]interface{}{}, "wb": map[string]interface{}{},
			"accounts": accountsBundle, "config": r.cfg,
			"exported_at": time.Now().Format(time.RFC3339), "app": "X-Box",
		}
		// 顶层单账号兼容位：取当前激活账号的 state
		if a := r.findAccount("trae", r.accounts.Trae.Active); a != nil {
			payload["trae"] = a.State
		}
		if a := r.findAccount("wb", r.accounts.Wb.Active); a != nil {
			payload["wb"] = a.State
		}
		b, _ := json.Marshal(payload)
		out := map[string]interface{}{
			"magic": signinBundleMagic, "v": 3,
			"data": base64.StdEncoding.EncodeToString(b),
		}
		// 用 ok 包一层（前端统一按 {ok:true} 判定成功）；导出的文件本体仍是纯净格式
		ok(w, map[string]interface{}{"export": out})
		return
	}
	ok(w, map[string]interface{}{"export": r.accounts})
}

// ============ 定时调度 ============

func (r *signinRuntime) schedulerLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	lastDay := ""
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
		}
		r.mu.Lock()
		t := r.cfg.CheckinTime
		_, done := r.history[time.Now().Format("2006-01-02")]
		r.mu.Unlock()
		if t == "" || done {
			continue
		}
		now := time.Now().Format("15:04")
		if now == t && lastDay != time.Now().Format("2006-01-02") {
			lastDay = time.Now().Format("2006-01-02")
			res := r.runOnce()
			_ = res
		}
	}
}

// ============ 工具 ============

func str(v interface{}) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}
