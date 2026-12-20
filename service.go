package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"routepilot/internal/autostart"
	"routepilot/internal/configgen"
	"routepilot/internal/elevate"
	"routepilot/internal/geoip"
	"routepilot/internal/kernel"
	"routepilot/internal/procid"
	"routepilot/internal/safego"
	"routepilot/internal/subscription"
	"routepilot/internal/sysproxy"

	"github.com/wailsapp/wails/v3/pkg/application"
	"golang.org/x/sys/windows"
)

// proxyBackup 记录接管系统代理之前的原始设置。
// 用户机器上很可能已经有别的代理软件在跑（比如另一个 Clash），
// 关掉自己的代理时必须把它原样还回去，而不是一律关闭。
//
// 这份记录要落盘：系统代理存在注册表里是持久的，但进程内存不是。
// 应用重启后必须能认出"注册表里那个地址是上次我自己设的"，
// 否则要么误占别人的设置，要么显示未开启而实际开着、还指向一个死端口。
type proxyBackup struct {
	Addr          string `json:"addr"`                    // 我们设进去的地址
	Server        string `json:"server"`                  // 接管前系统原本的地址
	Override      string `json:"override"`                // 接管前系统原本的绕过列表
	AutoConfigURL string `json:"autoConfigUrl,omitempty"` // 接管前系统原本的 PAC 地址
	Enabled       bool   `json:"enabled"`                 // 接管前系统原本是否启用
	Saved         bool   `json:"saved"`
	// Pending 表示恢复动作已经开始但尚未确认成功。下次启动必须优先重试，
	// 不能再把注册表里的旧地址当作"仍然由本程序接管"而去改写。
	Pending bool `json:"pending,omitempty"`
	// PendingServer 记录"开始恢复那一刻"注册表里的地址。恢复失败后如果
	// 用户/外部软件又改了代理，当前地址既不是它、也不是本程序接管值，
	// 说明外部已接管：必须放弃还原，绝不能覆盖用户的新设置。
	PendingServer string `json:"pendingServer,omitempty"`
}

// tunRestoreState 记录一次 TUN 原始代理恢复的字段级进度。
//
// 作用：恢复失败重试时，注册表可能同时存在三类值：
//   - 程序预期写入的目标值（Want.*）
//   - 程序开始恢复前的值（Begin.*，通常是 TUN 生效后被关闭的状态）
//   - 用户在两次恢复之间新设置的值
//
// 只有前两类允许继续覆盖；出现第三类必须停止并放弃旧快照。
// Begin/Want 随 Pending 一起原子落盘，进程崩溃后仍可判定。
type tunRestoreState struct {
	Begin proxyBackup `json:"begin"`
	Want  proxyBackup `json:"want"`
}

// systemProxyOps 把注册表操作抽成可替换的函数集合。
// 生产环境使用真实 sysproxy 实现；测试用它注入失败，验证事务与回滚。
type systemProxyOps struct {
	Current            func() (string, bool)
	Enable             func(string) error
	Disable            func() error
	SetEnabled         func(bool) error
	SetServer          func(string) error
	Override           func() string
	SetOverride        func(string) error
	AutoConfigURL      func() string
	SetAutoConfigURL   func(string) error
	ClearAutoConfigURL func() error
	WinHTTPRaw         func() ([]byte, error)
	RestoreWinHTTP     func([]byte) error
	EnableWinHTTP      func(string) error
}

func defaultSystemProxyOps() systemProxyOps {
	return systemProxyOps{
		Current:            sysproxy.Current,
		Enable:             sysproxy.Enable,
		Disable:            sysproxy.Disable,
		SetEnabled:         sysproxy.SetEnabled,
		SetServer:          sysproxy.SetServer,
		Override:           sysproxy.Override,
		SetOverride:        sysproxy.SetOverride,
		AutoConfigURL:      sysproxy.AutoConfigURL,
		SetAutoConfigURL:   sysproxy.SetAutoConfigURL,
		ClearAutoConfigURL: sysproxy.ClearAutoConfigURL,
		WinHTTPRaw:         sysproxy.WinHTTPRaw,
		RestoreWinHTTP:     sysproxy.RestoreWinHTTP,
		EnableWinHTTP:      sysproxy.EnableWinHTTP,
	}
}

const proxyStateFile = "proxy.json"

// dataDirOverride 仅用于测试，把数据目录指向临时目录。
// 后台 goroutine（看门狗、自动更新）也会调用 dataDir()，测试在 Cleanup 里
// 恢复变量时会与之并发，因此读写必须经锁，避免 -race 下的假阳性/真竞争。
var (
	dataDirMu       sync.RWMutex
	dataDirOverride string
)

func setDataDirOverride(dir string) {
	dataDirMu.Lock()
	dataDirOverride = dir
	dataDirMu.Unlock()
}

func getDataDirOverride() string {
	dataDirMu.RLock()
	defer dataDirMu.RUnlock()
	return dataDirOverride
}

// writeFileAtomic 允许测试注入写失败。生产实现见 atomicWriteFile。
var writeFileAtomic = atomicWriteFile

// removeProxyState 单独抽出来，便于测试“恢复成功但删除备份失败”的分支。
var removeProxyState = os.Remove

// processTargetPrefix 是进程规则里"指定节点/策略组"的值前缀。
// 例：target:NodeA。direct / proxy / follow 仍用原来的短值。
const processTargetPrefix = "target:"

// CoreService 是暴露给前端的唯一入口。所有方法都会生成 TypeScript 绑定。
type CoreService struct {
	app *application.App

	mgr *kernel.Manager
	api *kernel.Client
	// 内核异常退出的自动恢复策略。nil 表示尚未启动看门狗。
	watchdog *kernel.Watchdog

	// 系统代理注册表操作。默认走真实 sysproxy，测试可替换为故障注入版本。
	sys systemProxyOps
	// 管理员权限判断，测试可替换。
	elevated func() bool
	// 内核是否运行。测试可替换，避免为了测回滚而真的拉起内核。
	kernelRunningFn func() bool

	mu        sync.RWMutex
	mixedPort int
	apiPort   int
	dnsPort   int
	secret    string
	proxyOn   bool
	tunOn     bool
	mode      string
	quitting  bool
	backup    proxyBackup
	booted    bool
	bootErr   string
	// saveStateWarned 表示"app-state 落盘失败"已经提示过一次，
	// 避免同一轮持续失败时每次调用都往 bootErr 里追加重复文案。
	saveStateWarned bool
	// tunPrevProxyOn 记录"因为开 TUN 而被临时关掉的系统代理"。
	// 关 TUN 成功后据此恢复，避免丢失用户原本的接管状态。
	tunPrevProxyOn bool
	// tunPrevRegistry 记录开 TUN 前注册表里用户自己的代理设置（如外部的
	// Clash Verge / v2rayN）。开 TUN 会临时关闭它；关 TUN 后必须原样还
	// 回去，否则用户的外部代理会被静默丢掉、且退出后表现为"莫名断网"。
	//
	// 这份快照在真正修改注册表之前就必须落盘（见 setTUN），因为进程可能在
	// 关闭系统代理到内核重启完成之间被强制终止，只放内存会永久丢失恢复依据。
	tunPrevRegistry proxyBackup
	// tunAfterDisable 记录 TUN 生效后注册表的实际样貌。关 TUN 时用它判定
	// "用户是否在 TUN 运行期间主动改了代理"——只有注册表仍是我们离开时的
	// 样子才允许写回旧快照，否则放弃还原，绝不覆盖用户的新设置。
	tunAfterDisable proxyBackup
	// tunProxyPending 表示"TUN 已关闭但用户原始代理尚未恢复成功"。
	// 置位后会落盘，下次启动优先重试，避免网络配置永久停留在半关闭状态。
	tunProxyPending bool
	// tunRestoreTxn 是恢复过程中的字段级记录（Begin/Want），
	// 与 tunProxyPending 一起落盘，用于重试时区分程序写入与用户新设置。
	tunRestoreTxn *tunRestoreState

	// WinHTTP 是机器级代理设置，只有管理员能改。备份与"待还原"状态
	// 落 app-state，避免这次以普通权限退出后把服务流量指向死端口。
	winHTTPPending bool
	winHTTPBackup  []byte

	// 启动时要自动恢复的运行状态（从 app-state.json 读来）。
	// TUN 需要管理员，做不到就保持关闭；系统代理随时能开。
	restoreTUN   bool
	restoreProxy bool

	// GeoIP 查询器，用来把连接目标的 IP 定位到国家/经纬度。
	geoDB *geoip.DB

	// 订阅相关。subConfig 是机场返回的原始 Clash 配置，
	// 作为生成最终配置的骨架。
	subURL    string
	subConfig map[string]any
	subInfo   SubInfo
	subRaw    []byte // 机场返回的原始内容，用来判断自动更新后配置有没有真变化
	// 当前订阅里可作为"进程指定出口"的目标：显式节点名、策略组名，
	// 以及 provider 名称（provider 节点要在内核里按 provider 选择）。
	subTargets   map[string]bool
	subProviders []string

	// 多订阅列表。subs[i] 是第 i 个订阅的元信息，activeIdx 指向正在用的那个。
	subs      []subMeta
	activeIdx int

	// 按程序分流：进程匹配身份 → "proxy" / "direct" / "target:<节点>"。
	// 键优先是 path:<规范化完整路径>，拿不到路径时才降级为 name:<exe 名>。
	procRules map[string]string
	// 连接 → 进程身份的短周期解析缓存。只在 mihomo 缺少 processPath 时使用，
	// 规则键本身不包含 PID/创建时间，可跨重启稳定匹配。
	procTracker *procid.Tracker
	idLogMu     sync.Mutex
	idLogAt     map[string]time.Time

	// 网站分流：smartRouting 开启内置国内外分流；siteRules 是用户自定义
	// 的域名后缀规则，顺序即匹配顺序。
	smartRouting bool
	siteRules    []SiteRule

	// 生命周期串行化：Service 层的 Start/Stop/Restart/Shutdown 也必须
	// 串行，Manager 的进程锁不能保护 afterStart 这类异步副作用。
	lifeMu       sync.Mutex
	shuttingDown bool

	// proxyMu 串行化所有系统代理事务：用户手动开关、启动后的端口校正、
	// Stop/Shutdown 的还原、看门狗熔断恢复、TUN 切换中的代理部分。
	//
	// 锁顺序（必须遵守，否则会死锁）：
	//
	//	lifeMu → proxyMu → s.mu
	//
	// 反例：afterStart 在代理事务里绝不能再取 lifeMu；它只持有 proxyMu。
	// 持有 s.mu 期间禁止做注册表 I/O——那可能耗时数十毫秒并阻塞 Status 轮询。
	proxyMu sync.Mutex

	// tunChanging/tunTarget 表示一次 TUN 切换事务正在进行以及目标状态。
	// 注册表操作、内核重启、失败回滚都可能耗时，期间必须阻止并发的
	// SetSystemProxy(true)/reconcileProxy 重新打开系统代理，否则会出现
	// TUN 与系统代理同时生效的"双接管"。
	// 真正生效的 tunOn 只在重启成功后才提交。
	tunChanging bool
	tunTarget   bool

	// subsMu 串行化订阅事务的提交阶段：刷新、切换、删除、清空、自动更新
	// 都要经过它。网络下载必须在持锁之前完成，锁内只做落盘与内存提交，
	// 保证不会出现"刷新 A 的结果覆盖刚切换到的 B"这类半提交状态。
	// 锁顺序：subsMu → s.mu；不得在持有 subsMu 时调用 lifeMu 操作，
	// 因此内核重启放在释放 subsMu 之后。
	subsMu sync.Mutex

	// rulesMu 串行化进程/网站规则的读-改-写事务：快照 → 落盘 → 内存提交
	// 必须一气呵成，否则两个并发的修改会基于同一底稿互相覆盖对方的更新。
	// 锁顺序：rulesMu → s.mu；不与 proxyMu/lifeMu 同持。
	rulesMu sync.Mutex

	// procGenMu 串行化进程规则 generation 的发布与清理，避免两个并发
	// publish 互相删除对方刚写好的文件。
	procGenMu sync.Mutex
	// procProxyPath/procDirectPath 是当前已发布 provider 文件在 mihomo
	// 配置里的相对路径。默认回退到旧版平铺文件。
	procProxyPath  string
	procDirectPath string

	// 内核启动代际：每次成功启动生成新 token；Stop/Restart/Shutdown
	// 使旧 token 失效，防止晚到的 afterStart 修改新实例或已停止的状态。
	gen       uint64
	genCancel context.CancelFunc

	// afterStart 异步任务登记。Shutdown 会关闭入口并等待全部任务结束。
	afterMu     sync.Mutex
	afterWG     sync.WaitGroup
	afterClosed bool
	// afterVersionHook 仅用于测试：在 API /version 成功后、读取端口前插入 barrier。
	afterVersionHook func()
	// 用户明确选择"不再提示"的进程。
	ignored map[string]bool

	// 首次启动向导进度。只记录阶段/步骤/选择与完成时间，
	// **不记录订阅 URL**——订阅凭据在 subs.json 里已有唯一一份，
	// 不在这里复制第二份明文。
	wizardPhase string
	wizardStep  string
	wizardMode  string
	wizardNet   string
	wizardDone  int64
	// wizardApplyMu 串行化"应用向导配置"。用 TryLock 而非 Lock：
	// 重复点击要立刻被拒绝，而不是排队再启动一次内核。
	wizardApplyMu sync.Mutex

	trafficMu sync.Mutex
	lastUp    int64
	lastDown  int64
	lastTick  time.Time
	rateUp    int64
	rateDown  int64

	// 分钟级流量历史，落盘持久化。
	histMu  sync.Mutex
	history []TrafficSample

	// 节点延迟历史，记录每次测速。
	delayMu      sync.Mutex
	delayHistory map[string][]DelaySample

	// 内核版本缓存。Status 被前端高频轮询，/version 一分钟查一次就够。
	// 网络请求绝不能在持锁期间进行：内核僵死时一次请求要等满 2s 超时，
	// 会把所有 Status 调用者一起卡住。verInflight 保证同一时间只有
	// 一个请求在飞，其余调用者直接拿到旧值（宁可短暂空着也不叠加超时）。
	verMu        sync.Mutex
	verCache     string
	verCached    time.Time
	verFailUntil time.Time
	verInflight  bool

	// /connections 在同一轮轮询里会被 Traffic 和 Connections 各请求一次，
	// 这里做 500ms 短缓存，避免重复传输和序列化整张连接表。
	connMu      sync.Mutex
	connCache   *kernel.ConnectionsResp
	connCacheAt time.Time

	// 窗口位置记忆
	winX, winY, winW, winH int

	// 流量告警阈值（字节），0 = 关闭
	alertLimit int64
	// 已发过告警的日期（"2006-01-02"）。跨天自动失效，实现"当日一次"。
	alertSentDay string

	// 收藏节点名集合
	favorites map[string]bool

	// 用户手选的出口（策略组名 → 节点名），受 s.mu 保护。
	// 内核重启会丢掉选择，靠它写回。
	selections map[string]string

	// 地图上"本机"的坐标。默认东莞，可在设置里改；
	// 不在该地区的用户不改的话，地图连线和距离全是错的。
	homeLon, homeLat float64
	homeLabel        string
}

func NewCoreService() *CoreService {
	s := &CoreService{
		mixedPort: defaultMixedPort,
		apiPort:   defaultAPIPort,
		sys:       defaultSystemProxyOps(),
		elevated:  elevate.IsElevated,
		homeLon:   113.75, // 东莞
		homeLat:   23.02,
		homeLabel: "本机",
		// 默认使用旧版平铺文件；存在已发布的 generation 时由
		// loadProcRules/publishProcRules 更新为 procgen 路径。
		procProxyPath:  procProxyYAML,
		procDirectPath: procDirectYAML,
	}
	s.procTracker = procid.NewTracker(procid.WindowsSource(), 5*time.Second)
	s.procTracker.SetFileIDFunc(procid.FileIdentity)
	s.procTracker.SetVerifyFunc(procid.ProcessMatches)
	s.procTracker.SetLogger(func(format string, args ...any) { s.dbg(format, args...) })
	return s
}

// admin 统一走可替换的管理员判断，测试里可以模拟提权。
func (s *CoreService) admin() bool {
	if s.elevated != nil {
		return s.elevated()
	}
	return elevate.IsElevated()
}

func (s *CoreService) kernelRunning() bool {
	if s.kernelRunningFn != nil {
		return s.kernelRunningFn()
	}
	return s.mgr != nil && s.mgr.IsRunning()
}

// 默认端口刻意避开 Clash 生态惯用的 7890/7891/7897 和 9090。
// 这台机器上同时装着 Clash Verge 和 mini-clash，用 7890 必然被抢，
// 内核就会静默漂移，系统代理跟着指错端口——这类问题排查成本极高。
// 换到冷门号段后端口基本稳定，漂移检测退化成纯防御。
const (
	defaultMixedPort = 17890
	defaultAPIPort   = 19090
	defaultDNSPort   = 11053
)

// ---------- 视图模型 ----------

type AppStatus struct {
	State     string `json:"state"`
	PID       int    `json:"pid"`
	Uptime    int64  `json:"uptime"`
	Error     string `json:"error"`
	Version   string `json:"version"`
	ProxyOn   bool   `json:"proxyOn"`
	ProxyAddr string `json:"proxyAddr"`
	MixedPort int    `json:"mixedPort"`
	APIPort   int    `json:"apiPort"`
	Mode      string `json:"mode"`
	BootErr   string `json:"bootErr"`
	DataDir   string `json:"dataDir"`
	Tun       bool   `json:"tun"`
	Admin     bool   `json:"admin"`
}

type ConnView struct {
	ID          string `json:"id"`
	Host        string `json:"host"`
	Dest        string `json:"dest"`
	DestIP      string `json:"destIP"`
	Process     string `json:"process"`
	ProcessPath string `json:"processPath"`
	// ProcessKey 是稳定的进程匹配身份（path:... / name:...），
	// 前端用它聚合与设置规则，避免同名不同目录的程序被合并。
	ProcessKey string `json:"processKey"`
	Chains     string `json:"chains"`
	Rule       string `json:"rule"`
	Upload     int64  `json:"upload"`
	Download   int64  `json:"download"`
	Start      string `json:"start"`
	Network    string `json:"network"`
}

type TrafficView struct {
	UpTotal   int64 `json:"upTotal"`
	DownTotal int64 `json:"downTotal"`
	UpRate    int64 `json:"upRate"`
	DownRate  int64 `json:"downRate"`
}

// SubInfo 是订阅的元信息，给前端展示用。
type SubInfo struct {
	URL       string `json:"url"`
	Name      string `json:"name"`
	Nodes     int    `json:"nodes"`
	Groups    int    `json:"groups"`
	Rules     int    `json:"rules"`
	FetchedAt int64  `json:"fetchedAt"`
	Insecure  bool   `json:"insecure"`
	Upload    int64  `json:"upload"`
	Download  int64  `json:"download"`
	Total     int64  `json:"total"`
	Expire    int64  `json:"expire"`
	WebPage   string `json:"webPage"`
	UpdateHrs int    `json:"updateHrs"`
	Error     string `json:"error"`
}

// NodeView 是节点/策略组列表项。
type NodeView struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Delay int    `json:"delay"`
	Group bool   `json:"group"`
	Now   string `json:"now"`
	Count int    `json:"count"`
}

// ---------- 初始化 ----------

// 数据目录名。产品改名过两次：ProxDeck → NexusLink → RoutePilot。
// 旧目录在首次启动时由 migrateDataDir 按顺序搬过来，
// 谁在就搬谁——NexusLink 排前面，避免用更老的 ProxDeck 数据覆盖。
const (
	dataDirName = "RoutePilot"
)

var legacyDirNames = []string{"NexusLink", "ProxDeck"}

func dataDir() string {
	if d := getDataDirOverride(); d != "" {
		return d
	}
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	return filepath.Join(base, dataDirName)
}

// userConfigDir 便于测试替换，生产环境就是 os.UserConfigDir。
var userConfigDir = os.UserConfigDir

// migrateDataDir 把旧数据目录搬到新名字下。
//
// 迁移必须是"全有或全无"：旧实现直接 copy 到正式目录，只在返回错误时清理，
// 进程在复制中途被杀就会留下缺文件的正式目录，而下次启动看到"目录已存在"
// 直接跳过——配置永久缺一半且再也不会重试。
//
// 现在的做法：
//   - 复制到 <base>/<dataDirName>.tmp-<ts>，成功后 rename 成正式目录；
//   - 正式目录里写 .migrated 标记，只有看到标记才认为迁移完成；
//   - 正式目录已存在（半成品或上次崩溃）时只补缺，绝不覆盖已有文件；
//   - 上次中断留下的 tmp 目录在下次启动清理。
func (s *CoreService) migrateDataDir() {
	base, err := userConfigDir()
	if err != nil {
		return
	}
	newDir := filepath.Join(base, dataDirName)
	marker := filepath.Join(newDir, dataDirMigratedMarker)

	if _, err := os.Stat(marker); err == nil {
		return // 迁移已完成
	}
	// 上次中断留下的临时目录没有价值，先清掉，避免越积越多。
	cleanupMigrateTempDirs(base)

	// 按新旧程度依次找：改名链是 ProxDeck → NexusLink → RoutePilot，
	// 越靠前越新。两个旧目录都在时只搬 NexusLink。
	var oldDir string
	for _, legacy := range legacyDirNames {
		p := filepath.Join(base, legacy)
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			oldDir = p
			break
		}
	}
	if oldDir == "" {
		// 没有可迁移的数据：正式目录若已存在就补标记，避免每次启动重复扫描。
		if fi, err := os.Stat(newDir); err == nil && fi.IsDir() {
			_ = writeMigrateMarker(newDir)
		}
		return
	}

	// 正式目录还不存在且同一卷：rename 天然原子，最干净。
	if _, err := os.Stat(newDir); os.IsNotExist(err) {
		if err := os.Rename(oldDir, newDir); err == nil {
			if err := writeMigrateMarker(newDir); err != nil {
				s.dbg("data dir migrate marker failed: %v", err)
			}
			return
		}
	}

	// 跨卷、被占用，或正式目录已是半成品：先完整复制到临时目录。
	tmpDir := fmt.Sprintf("%s.tmp-%d", newDir, time.Now().UnixNano())
	if err := copyDirAll(oldDir, tmpDir); err != nil {
		// 临时目录不完整，直接丢弃；正式目录与旧目录都不受影响。
		_ = os.RemoveAll(tmpDir)
		s.dbg("data dir migrate skipped: %v", err)
		return
	}
	if _, err := os.Stat(newDir); os.IsNotExist(err) {
		if err := os.Rename(tmpDir, newDir); err != nil {
			_ = os.RemoveAll(tmpDir)
			s.dbg("data dir migrate rename failed: %v", err)
			return
		}
	} else {
		// 半成品正式目录：只补缺，绝不覆盖用户/上次已经写入的文件。
		if err := copyDirMissing(tmpDir, newDir); err != nil {
			_ = os.RemoveAll(tmpDir)
			s.dbg("data dir migrate merge skipped: %v", err)
			return
		}
		_ = os.RemoveAll(tmpDir)
	}
	// 全部内容就位后才写标记；标记写失败就保留旧目录，下次继续补。
	if err := writeMigrateMarker(newDir); err != nil {
		s.dbg("data dir migrate marker failed: %v", err)
		return
	}
	// 只有确认新目录完整才允许删旧目录。
	_ = os.RemoveAll(oldDir)
}

// dataDirMigratedMarker 标记"迁移已完成"。没有它一律视为半成品。
const dataDirMigratedMarker = ".migrated"

func writeMigrateMarker(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	content := fmt.Sprintf("migrated at %s\n", time.Now().Format(time.RFC3339))
	return writeFileAtomic(filepath.Join(dir, dataDirMigratedMarker), []byte(content), 0o644)
}

// cleanupMigrateTempDirs 删除 <base>/<dataDirName>.tmp-* 残留目录。
func cleanupMigrateTempDirs(base string) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	prefix := dataDirName + ".tmp-"
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(base, e.Name()))
	}
}

// copyDirMissing 把 src 复制到 dst，但目标已存在同名项时一律跳过。
// 迁移只能补缺：正式目录里可能已经有用户/上次写入更新的文件。
func copyDirMissing(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	var failed []string
	for _, e := range entries {
		srcPath := filepath.Join(src, e.Name())
		dstPath := filepath.Join(dst, e.Name())
		if _, err := os.Stat(dstPath); err == nil {
			continue // 已存在，保留目标版本
		}
		if e.IsDir() {
			if err := copyDirMissing(srcPath, dstPath); err != nil {
				failed = append(failed, e.Name()+"/")
			}
			continue
		}
		b, err := os.ReadFile(srcPath)
		if err != nil {
			failed = append(failed, e.Name())
			continue
		}
		mode := os.FileMode(0o644)
		if fi, statErr := e.Info(); statErr == nil && fi.Mode().Perm() != 0 {
			mode = fi.Mode().Perm() | 0o200
		}
		if err := writeFileAtomic(dstPath, b, mode); err != nil {
			failed = append(failed, e.Name())
		}
	}
	if len(failed) > 0 {
		head := failed
		if len(head) > 3 {
			head = head[:3]
		}
		return fmt.Errorf("%d 个文件补齐失败（%s）",
			len(failed), strings.Join(head, ", "))
	}
	return nil
}

// copyDirAll 递归复制目录。
//
// 任何文件复制失败都必须反映到返回值：调用方据此决定是否删除旧目录。
// 之前失败一律 continue、永远返回 nil，随后 RemoveAll 旧目录，
// 被占用（比如旧实例没退干净的 mihomo.exe）的文件就这样丢了。
func copyDirAll(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	var failed []string
	for _, e := range entries {
		srcPath := filepath.Join(src, e.Name())
		dstPath := filepath.Join(dst, e.Name())
		if e.IsDir() {
			if err := copyDirAll(srcPath, dstPath); err != nil {
				failed = append(failed, e.Name()+"/")
			}
			continue
		}
		b, err := os.ReadFile(srcPath)
		if err != nil {
			failed = append(failed, e.Name())
			continue
		}
		// 保留原文件权限，但始终给所有者写权限：迁移前 config.yaml /
		// 订阅文件可能只有 0600，统一按 0644 重写会放宽权限；若源文件是
		// 只读的，也不能把目标文件复制成只读，否则后续保存会失败。
		mode := os.FileMode(0o644)
		if fi, statErr := e.Info(); statErr == nil && fi.Mode().Perm() != 0 {
			mode = fi.Mode().Perm() | 0o200
		}
		if err := writeFileAtomic(dstPath, b, mode); err != nil {
			failed = append(failed, e.Name())
		}
	}
	if len(failed) > 0 {
		// 只报前几个，避免日志刷屏
		head := failed
		if len(head) > 3 {
			head = head[:3]
		}
		return fmt.Errorf("%d 个文件复制失败（%s），旧目录已保留",
			len(failed), strings.Join(head, ", "))
	}
	return nil
}

// ensureGeodata 把内置的 GeoIP / GeoSite 数据库释放到数据目录。
// 大小一致就跳过，避免每次启动都写十几兆。
func ensureGeodata(dir string) {
	files := map[string][]byte{
		"geoip.metadb": geoipEmbed,
		"geosite.dat":  geositeEmbed,
	}
	for name, data := range files {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Size() == int64(len(data)) {
			continue
		}
		_ = writeFileAtomic(p, data, 0o644)
	}
}

// randomSecret 生成控制 API 的鉴权密钥。
// 熵不足时绝不回退到固定串——那等于把控制接口对本机所有程序敞开。
func randomSecret() (string, error) {
	b := make([]byte, 32)
	for i := 0; i < 3; i++ {
		if _, err := rand.Read(b); err == nil {
			return hex.EncodeToString(b), nil
		}
	}
	return "", fmt.Errorf("无法生成控制 API 密钥：系统随机源不可用")
}

// pickPort 返回一个尽量不冲突的端口：从 prefer 开始往上找。
func pickPort(prefer int) int {
	for p := prefer; p < prefer+60; p++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			_ = ln.Close()
			return p
		}
	}
	return prefer
}

// Boot 完成一次性准备：释放内核、生成配置、启动进程。
// 内核启动是异步的，前端靠轮询 Status 感知状态变化。
func (s *CoreService) Boot() {
	// 迁移必须在任何读写数据目录的操作之前完成
	s.migrateDataDir()

	dir := dataDir()
	s.mu.Lock()
	if s.booted {
		s.mu.Unlock()
		return
	}
	s.booted = true
	s.mu.Unlock()

	// 读上次的运行状态（模式、TUN、系统代理），启动后按需恢复。
	s.loadAppState()

	// 上次恢复失败留下的备份必须优先处理：先还原用户原始配置，
	// 再决定是否要按旧意图重新接管。
	s.recoverPendingProxyRestore()

	// 上次关 TUN 时用户原始系统代理没恢复成功（崩溃/写注册表失败）：
	// TUN 已不生效，启动时补做恢复，避免代理停留在"已关闭"状态。
	if err := s.retryTunProxyRestore(); err != nil {
		s.appendBootErr("上次 TUN 关闭时系统代理未恢复完成: " + err.Error())
	}

	// 管理员进程启动时，把之前用 Run 键配置的普通自启升级为
	// HighestAvailable 计划任务，TUN 下次开机就不用再手动提权。
	if s.admin() {
		if err := autostart.UpgradeIfElevated(); err != nil {
			s.dbg("autostart upgrade failed: %v", err)
		}
	}
	// 上次进程异常退出可能留下被接管的 WinHTTP，提权启动时先还原。
	if err := s.restoreWinHTTPIfPending(); err != nil {
		s.dbg("boot: restore WinHTTP failed: %v", err)
		s.mu.RLock()
		pendingWinHTTP := s.winHTTPPending
		s.mu.RUnlock()
		if pendingWinHTTP {
			s.appendBootErr("上次的 WinHTTP 代理设置尚未还原，请以管理员身份重启完成还原")
		}
	}

	// GeoIP 用于地图上标注连接目标的位置。加载失败不影响主功能，
	// 只是地图上少一层"目标点"。
	if db, err := geoip.Load(geoipEmbed); err == nil {
		s.geoDB = db
	}

	mgr := kernel.NewManager(dir)
	s.mgr = mgr

	if _, err := mgr.EnsureBinary(embeddedKernel); err != nil {
		s.failBoot(err)
		return
	}
	// wintun.dll 是 TUN 模式的虚拟网卡驱动，提前放好，省得开启 TUN 时才发现缺文件。
	mgr.EnsureAux(map[string][]byte{"wintun.dll": wintunDLL})
	// 内核没有 GeoIP 数据库会去 GitHub 现下，国内基本卡死在这里。
	// 直接内置一份，保证断网/新机器也能首次启动。
	ensureGeodata(dir)

	sec, err := randomSecret()
	if err != nil {
		s.failBoot(err)
		return
	}

	s.mu.Lock()
	s.secret = sec
	s.mixedPort = pickPort(defaultMixedPort)
	s.apiPort = pickPort(defaultAPIPort)
	s.dnsPort = pickPort(defaultDNSPort)
	s.api = kernel.NewClient(fmt.Sprintf("127.0.0.1:%d", s.apiPort), s.secret)
	api := s.api
	apiPort := s.apiPort
	s.mu.Unlock()

	// 启动成功以控制 API 真正可访问为准，而不是进程活着。
	mgr.SetStartupValidation(
		fmt.Sprintf("127.0.0.1:%d", apiPort),
		func(ctx context.Context) error {
			_, err := api.Version(ctx)
			return err
		},
		15*time.Second,
	)

	// 如果上次用过订阅，直接拿本地缓存起，不用等网络。
	s.loadSavedSubscription()
	s.loadProcRules()
	s.loadSiteRules()
	s.loadIgnored()
	_ = s.writeProcRulesYAML()

	confPath, err := configgen.Write(dir, s.options())
	if err != nil {
		s.failBoot(err)
		return
	}

	if err := mgr.Start(confPath); err != nil {
		s.failBoot(err)
		return
	}

	gen, genCtx := s.beginKernelGeneration()
	s.startAutoUpdate()
	s.startHistorySampler()
	s.startKernelWatchdog()
	s.startNetworkHealthCheck()
	s.afterStart(gen, genCtx)
}

// options 汇总当前端口与密钥，供生成配置使用。
func (s *CoreService) options() configgen.Options {
	// IPv6 出口探测放在取锁之前：缓存未命中时最多阻塞约 1.2 秒，
	// 不能持有 RLock 期间做网络 IO，否则会拖住 TUN 切换等写操作。
	// 探测结果决定是否在配置里熔断 IPv6（见 configgen.Options.IPv6Unreachable）。
	ipv6Unreachable := configgen.IPv6Unreachable()
	s.mu.RLock()
	defer s.mu.RUnlock()
	mode := s.mode
	if mode == "" {
		mode = "rule"
	}

	// TUN 以当前期望态为准。restoreTUN 只表示"上次退出时开着"，
	// 用于启动阶段的一次性恢复，不能拿来生成配置——否则会话内开关
	// TUN 改不动配置，界面显示和实际行为会脱节。
	// TUN 切换事务进行中时，生成配置必须使用事务目标态，而不是尚未提交的 tunOn。
	wantTUN := s.tunOn
	if s.tunChanging {
		wantTUN = s.tunTarget
	}
	wantTUN = wantTUN && s.admin()

	mainGroup := configgen.MainProxyGroup(s.subConfig)
	procPlan := buildProcessTargetPlan(s.procRules, s.subTargets, s.subProviders)
	sitePlan := buildSiteRulePlan(s.siteRules, s.subTargets, s.subProviders, mainGroup)
	combined := mergeTargetPlans(procPlan, sitePlan)

	return configgen.Options{
		MixedPort:          s.mixedPort,
		APIPort:            s.apiPort,
		DNSListen:          s.dnsPort,
		Secret:             s.secret,
		Mode:               mode,
		Tun:                wantTUN,
		ProcessRules:       true,
		ProcessProxyPath:   s.procProxyPath,
		ProcessDirectPath:  s.procDirectPath,
		ProcessCustomRules: procPlan.Rules,
		ProcessGroups:      combined.Groups,
		SiteRules:          sitePlan.Rules,
		SmartRouting:       s.smartRouting,
		IPv6Unreachable:    ipv6Unreachable,
		Base:               s.subConfig,
	}
}

// processTargetSelection 描述一个需要在内核就绪后执行的组选择。
type processTargetSelection struct {
	Group          string
	Target         string
	ProviderBacked bool
}

type processTargetPlan struct {
	Groups     []map[string]any
	Rules      []string
	Selections []processTargetSelection
}

// processTargetGroupName 为"进程指定出口"生成稳定的隐藏组名。
// 用目标名哈希而不是直接拼名字，避免逗号、中文等字符影响规则结构。
func processTargetGroupName(target string) string {
	sum := sha256.Sum256([]byte(target))
	return configgen.ProcessGroupPrefix + hex.EncodeToString(sum[:4])
}

// buildProcessTargetPlan 把进程规则映射成隐藏策略组 + 匹配规则。
//
// 键优先是 path:<完整路径>，生成 PROCESS-PATH；旧数据或无法获取路径的
// 进程降级为 name:<exe 名>，生成 PROCESS-NAME。路径规则可以区分同名
// 但位于不同目录的程序。
//
// 目标分两类：
//   - 显式节点/策略组：配置解析阶段就存在，组里直接放 [target] 即可。
//   - provider 节点：解析阶段还不存在，组用 use 引用 provider，等内核
//     启动后再通过 API 把组选到目标节点；失败时回退 DIRECT。
func buildProcessTargetPlan(rules map[string]string, targets map[string]bool, providers []string) processTargetPlan {
	plan := processTargetPlan{}
	if len(rules) == 0 {
		return plan
	}

	keys := make([]string, 0, len(rules))
	for key := range rules {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	groupsByTarget := map[string]bool{}
	for _, key := range keys {
		policy := rules[key]
		if !strings.HasPrefix(policy, processTargetPrefix) {
			continue
		}
		target := strings.TrimSpace(strings.TrimPrefix(policy, processTargetPrefix))
		if target == "" || strings.HasPrefix(target, configgen.ProcessGroupPrefix) {
			continue
		}
		ident, ok := procid.ParseKey(key)
		if !ok {
			continue
		}
		if _, err := ident.RulePayload(); err != nil {
			continue
		}

		group := processTargetGroupName(target)
		if !groupsByTarget[target] {
			g := map[string]any{"name": group, "type": "select"}
			if targets[target] {
				g["proxies"] = []any{target}
				plan.Selections = append(plan.Selections, processTargetSelection{Group: group, Target: target})
			} else if len(providers) > 0 {
				// provider 节点：先放 DIRECT 兜底，再引用所有 provider；
				// 内核就绪后选到具体节点，选不中就退回 DIRECT。
				use := make([]any, 0, len(providers))
				for _, p := range providers {
					use = append(use, p)
				}
				g["proxies"] = []any{"DIRECT"}
				g["use"] = use
				plan.Selections = append(plan.Selections, processTargetSelection{
					Group: group, Target: target, ProviderBacked: true,
				})
			} else {
				// 目标已不存在且没有 provider 兜底，忽略，进程回到跟随规则。
				continue
			}
			plan.Groups = append(plan.Groups, g)
			groupsByTarget[target] = true
		}
		if rule, err := ident.Rule(group); err == nil {
			plan.Rules = append(plan.Rules, rule)
		}
	}
	return plan
}

// normalizeSiteRuleType 规范化规则类型；旧数据没有 type 字段时按后缀处理。
func normalizeSiteRuleType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", siteRuleSuffix, "domain-suffix":
		return siteRuleSuffix, nil
	case siteRuleExact, "domain":
		return siteRuleExact, nil
	default:
		return "", fmt.Errorf("不支持的网站匹配类型: %s", raw)
	}
}

// buildSiteRulePlan 把网站规则映射成 DOMAIN / DOMAIN-SUFFIX 规则。
//
// 显式节点/策略组与 DIRECT 直接作为规则出口；provider 节点在配置阶段
// 还不存在，需要生成隐藏 select 组（复用进程分流的组与选中逻辑）。
func buildSiteRulePlan(rules []SiteRule, targets map[string]bool, providers []string, mainGroup string) processTargetPlan {
	plan := processTargetPlan{}
	if len(rules) == 0 {
		return plan
	}
	groupsByTarget := map[string]bool{}

	// 精确域名比后缀更具体，必须排在前面；否则先写的后缀规则会
	// 抢先命中，精确规则永远轮不到。
	ordered := append([]SiteRule(nil), rules...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ti, _ := normalizeSiteRuleType(ordered[i].Type)
		tj, _ := normalizeSiteRuleType(ordered[j].Type)
		return ti == siteRuleExact && tj != siteRuleExact
	})

	for _, r := range ordered {
		domain, err := normalizeSiteDomain(r.Domain)
		if err != nil {
			continue
		}
		ruleType, err := normalizeSiteRuleType(r.Type)
		if err != nil {
			continue
		}
		target := ""
		switch {
		case r.Policy == "direct":
			target = "DIRECT"
		case r.Policy == "proxy":
			target = mainGroup
		case strings.HasPrefix(r.Policy, processTargetPrefix):
			target = strings.TrimSpace(strings.TrimPrefix(r.Policy, processTargetPrefix))
		}
		if target == "" || strings.ContainsAny(target, ",\n\r\t\x00") {
			continue
		}

		ruleTarget := target
		if target != "DIRECT" && !builtinGroupNames[target] &&
			!targets[target] && !strings.EqualFold(target, mainGroup) {
			if len(providers) == 0 {
				continue
			}
			group := processTargetGroupName(target)
			if !groupsByTarget[target] {
				use := make([]any, 0, len(providers))
				for _, p := range providers {
					use = append(use, p)
				}
				plan.Groups = append(plan.Groups, map[string]any{
					"name": group, "type": "select", "proxies": []any{"DIRECT"}, "use": use,
				})
				plan.Selections = append(plan.Selections, processTargetSelection{
					Group: group, Target: target, ProviderBacked: true,
				})
				groupsByTarget[target] = true
			}
			ruleTarget = group
		}
		rulePrefix := "DOMAIN-SUFFIX"
		if ruleType == siteRuleExact {
			rulePrefix = "DOMAIN"
		}
		plan.Rules = append(plan.Rules, fmt.Sprintf("%s,%s,%s", rulePrefix, domain, ruleTarget))
	}
	return plan
}

// mergeTargetPlans 合并进程与网站规则产生的隐藏组/选中动作，避免同名组重复。
func mergeTargetPlans(parts ...processTargetPlan) processTargetPlan {
	out := processTargetPlan{}
	seenGroup := map[string]bool{}
	seenSel := map[string]bool{}
	for _, p := range parts {
		for _, g := range p.Groups {
			name, _ := g["name"].(string)
			if name == "" || seenGroup[name] {
				continue
			}
			seenGroup[name] = true
			out.Groups = append(out.Groups, g)
		}
		for _, sel := range p.Selections {
			key := sel.Group + "\x00" + sel.Target
			if seenSel[key] {
				continue
			}
			seenSel[key] = true
			out.Selections = append(out.Selections, sel)
		}
	}
	return out
}

// normalizeSiteDomain 规范化用户输入的域名后缀。
func normalizeSiteDomain(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	if d == "" {
		return "", fmt.Errorf("域名不能为空")
	}
	if strings.Contains(d, "://") {
		return "", fmt.Errorf("只填域名，不要带 http:// 或路径")
	}
	if strings.ContainsAny(d, ",\n\r\t\x00 /\\") {
		return "", fmt.Errorf("域名不能包含空格、逗号、斜杠或控制字符")
	}
	d = strings.TrimPrefix(d, ".")
	d = strings.TrimSuffix(d, ".")
	if d == "" || !strings.Contains(d, ".") {
		return "", fmt.Errorf("请输入完整域名，例如 example.com")
	}
	if net.ParseIP(d) != nil {
		return "", fmt.Errorf("这里只支持域名，IP 请用订阅/GEOIP 规则")
	}
	for _, label := range strings.Split(d, ".") {
		if label == "" || len(label) > 63 {
			return "", fmt.Errorf("域名格式不正确: %s", d)
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", fmt.Errorf("域名标签不能以连字符开头或结尾: %s", label)
		}
		for _, r := range label {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
				continue
			}
			return "", fmt.Errorf("域名只支持英文、数字、连字符: %s", d)
		}
	}
	return d, nil
}

// reloadConfig 让内核重新读取生成的配置，不重启进程。
func (s *CoreService) reloadConfig(path string) error {
	if s.api == nil {
		return fmt.Errorf("内核 API 未就绪")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return s.api.ReloadConfig(ctx, path)
}

// selectProcessTargets 把 provider 支撑的隐藏组选到具体节点。
// 显式节点/组在配置里只有单个成员，会自动选中；这里统一补一次，
// 失败时 provider 组退回 DIRECT，避免悄悄用第一个节点。
func (s *CoreService) selectProcessTargets() {
	if s.api == nil || s.mgr == nil || !s.mgr.IsRunning() {
		return
	}
	s.mu.RLock()
	mainGroup := configgen.MainProxyGroup(s.subConfig)
	procPlan := buildProcessTargetPlan(s.procRules, s.subTargets, s.subProviders)
	sitePlan := buildSiteRulePlan(s.siteRules, s.subTargets, s.subProviders, mainGroup)
	plan := mergeTargetPlans(procPlan, sitePlan)
	s.mu.RUnlock()
	if len(plan.Selections) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, sel := range plan.Selections {
		if err := s.api.Select(ctx, sel.Group, sel.Target); err != nil {
			s.dbg("select process target %s -> %s failed: %v", sel.Group, sel.Target, err)
			if sel.ProviderBacked {
				if fallbackErr := s.api.Select(ctx, sel.Group, "DIRECT"); fallbackErr != nil {
					s.dbg("fallback process target %s -> DIRECT failed: %v", sel.Group, fallbackErr)
				}
			}
		}
	}
}

// beginKernelGeneration 为一次成功启动生成新代际。
// 旧代际的 context 会被取消，旧 afterStart 任务不会继续产生副作用。
func (s *CoreService) beginKernelGeneration() (uint64, context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.genCancel != nil {
		s.genCancel()
	}
	s.gen++
	gen := s.gen
	s.genCancel = cancel
	s.mu.Unlock()
	return gen, ctx
}

// invalidateKernelGeneration 让当前启动代际失效。
func (s *CoreService) invalidateKernelGeneration() {
	s.mu.Lock()
	s.gen++
	if s.genCancel != nil {
		s.genCancel()
		s.genCancel = nil
	}
	s.mu.Unlock()
}

// generationCurrent 判断异步任务是否仍属于当前内核实例。
func (s *CoreService) generationCurrent(gen uint64, ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	s.mu.RLock()
	ok := s.gen == gen && !s.quitting && !s.shuttingDown
	s.mu.RUnlock()
	return ok
}

// spawnAfterTask 登记并启动一个 afterStart 任务。
// Shutdown 关闭入口后不再接受新任务，并会等待已登记任务退出。
func (s *CoreService) spawnAfterTask(gen uint64, parent context.Context, fn func(context.Context)) {
	s.afterMu.Lock()
	if s.afterClosed {
		s.afterMu.Unlock()
		return
	}
	s.afterWG.Add(1)
	s.afterMu.Unlock()

	s.goSafe("启动后置任务", func() {
		defer s.afterWG.Done()
		fn(parent)
	})
}

// waitAfterTasks 等待已登记的 afterStart 任务结束。
// closeGate=true 用于 Shutdown，永久禁止后续任务。
func (s *CoreService) waitAfterTasks(closeGate bool) {
	if closeGate {
		s.afterMu.Lock()
		s.afterClosed = true
		s.afterMu.Unlock()
	}
	s.afterWG.Wait()
}

// afterStart 等内核就绪后，把真实监听端口同步回来。
//
// mihomo 在端口被占用时会自动顺延（7890 → 7891），配置里写的端口因此
// 不一定是它真正监听的端口。如果系统代理指向一个没人监听的端口，
// 用户的表现就是"一开代理就断网"。所以必须以内核自报为准。
//
// 所有阻塞步骤前后都验证 generation；Stop/Restart/Shutdown 会取消旧代际
// 并等待任务退出，防止晚到的任务修改新实例或恢复后的代理状态。
func (s *CoreService) afterStart(gen uint64, parent context.Context) {
	if s.api == nil {
		return
	}
	s.spawnAfterTask(gen, parent, func(parent context.Context) {
		ctx, cancel := context.WithTimeout(parent, 15*time.Second)
		defer cancel()

		for {
			if !s.generationCurrent(gen, ctx) {
				return
			}
			if _, err := s.api.Version(ctx); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}

		if !s.generationCurrent(gen, ctx) {
			return
		}
		if s.afterVersionHook != nil {
			s.afterVersionHook()
		}
		if !s.generationCurrent(gen, ctx) {
			return
		}
		cfg, err := s.api.Configs(ctx)
		if err != nil || cfg.MixedPort <= 0 {
			return
		}
		if !s.generationCurrent(gen, ctx) {
			return
		}

		s.mu.Lock()
		if s.gen != gen {
			s.mu.Unlock()
			return
		}
		changed := s.mixedPort != cfg.MixedPort
		s.mixedPort = cfg.MixedPort
		proxyOn := s.proxyOn
		s.mu.Unlock()

		// 端口变化时如果系统代理已开着，得跟着改正，否则立刻断网。
		// 这次写入同样在代理事务锁内，并再次校验代际。
		if changed && proxyOn {
			if !s.generationCurrent(gen, ctx) {
				return
			}
			if err := s.updateSystemProxyPort(gen, ctx, cfg.MixedPort); err != nil {
				if errors.Is(err, errProxyStale) {
					return
				}
				s.dbg("afterStart: update proxy port failed: %v", err)
				s.appendBootErr("系统代理端口校正失败: " + err.Error())
			}
		}

		if !s.generationCurrent(gen, ctx) {
			return
		}
		s.reconcileProxyForGeneration(gen, ctx)

		// 恢复上次退出时的接管状态。
		// TUN 的配置在生成阶段已经带上，这里只同步标记；
		// 系统代理要显式开一次。
		if !s.generationCurrent(gen, ctx) {
			return
		}
		s.mu.Lock()
		if s.gen != gen {
			s.mu.Unlock()
			return
		}
		wantTUN, wantProxy, tunNeedsAdmin := startupRestorePlan(s.restoreTUN, s.restoreProxy, s.admin())
		s.restoreTUN = false
		s.restoreProxy = false
		s.mu.Unlock()

		if tunNeedsAdmin {
			// TUN 模式下系统代理本来就是关的，TUN 再起不来就等于零接管：
			// 用户重启电脑后发现浏览器完全打不开。这里必须兜一层——
			// 至少把系统代理开起来，保证能上网，同时明确告知 TUN 没恢复。
			s.appendBootErr("上次退出时 TUN 是开启状态，但本次启动没有管理员权限，TUN 未能恢复。" +
				"已临时改用系统代理，浏览器等程序可以正常上网；请以管理员身份重启本程序恢复 TUN，" +
				"把开机自启改为管理员计划任务后开机即可静默提权。")
		}

		if wantTUN {
			if s.generationCurrent(gen, ctx) {
				s.mu.Lock()
				if s.gen == gen {
					s.tunOn = true
				}
				s.mu.Unlock()
			}
		} else if wantProxy && s.generationCurrent(gen, ctx) {
			if err := s.setSystemProxyForGeneration(gen, ctx); err != nil {
				if errors.Is(err, errProxyStale) {
					return
				}
				s.dbg("afterStart: restore system proxy failed: %v", err)
				s.appendBootErr("恢复系统代理失败: " + err.Error())
			}
		}

		if !s.generationCurrent(gen, ctx) {
			return
		}
		// 进程/网站指定到 provider 节点的隐藏组需要显式选中。
		s.selectProcessTargets()
		// 再把用户上次手选的出口写回去：内核重启后选择器会回到默认项，
		// 不恢复的话用户会觉得"配置变了"。
		s.restoreSelections()
	})
}

// startupRestorePlan 决定启动后要恢复哪种接管方式。
//
// 关键约定：上次是 TUN 但没有管理员权限时，不能什么都不做——
// TUN 模式下系统代理本来就是关的，什么都不做等于"零接管"，
// 用户重启电脑后的表现就是浏览器完全打不开。这里回落到系统代理，
// 至少保证能上网，同时由调用方告知 TUN 没恢复。
func startupRestorePlan(restoreTUN, restoreProxy, admin bool) (wantTUN, wantProxy, warnNoAdmin bool) {
	if restoreTUN {
		if admin {
			return true, false, false
		}
		return false, true, true
	}
	return false, restoreProxy, false
}

func (s *CoreService) setBootErr(msg string) {
	s.mu.Lock()
	s.bootErr = msg
	s.mu.Unlock()
}

// failBoot 记录启动错误，并回滚上次遗留在注册表里的系统代理接管记录。
//
// Boot 失败时 afterStart 不会执行，reconcileProxy 也就没有机会校正。
// 如果上次退出时系统代理仍指向本程序的内核端口，这次内核又没起来，
// 注册表里就留下一个指向死端口的代理——用户表现为"开机直接断网"，
// 而 Shutdown 只认内存里的 proxyOn，同样不会处理。
func (s *CoreService) failBoot(err error) {
	s.setBootErr(err.Error())
	if restoreErr := s.restoreSystemProxy(); restoreErr != nil {
		s.dbg("boot failure: restore system proxy failed: %v", restoreErr)
		s.appendBootErr(fmt.Sprintf("系统代理恢复失败，备份已保留: %v", restoreErr))
	}
	if restoreErr := s.restoreWinHTTPIfPending(); restoreErr != nil {
		s.dbg("boot failure: restore WinHTTP failed: %v", restoreErr)
		s.appendBootErr(fmt.Sprintf("WinHTTP 恢复失败，备份已保留: %v", restoreErr))
	}
}

// appendBootErr 保留已有启动错误，不做覆盖。
func (s *CoreService) appendBootErr(msg string) {
	s.mu.Lock()
	if s.bootErr == "" {
		s.bootErr = msg
	} else {
		s.bootErr += "；" + msg
	}
	s.mu.Unlock()
}

// recoverPendingProxyRestore 在启动阶段优先重试上次未完成的系统代理恢复。
// 成功则清除旧的 proxyOn 意图，避免 afterStart 又把代理打开。
func (s *CoreService) recoverPendingProxyRestore() {
	st, err := readProxyState()
	if err != nil {
		s.setBootErr("系统代理备份损坏，已保留原文件: " + err.Error())
		s.mu.Lock()
		s.restoreProxy = false
		s.mu.Unlock()
		return
	}
	if !st.Saved || !st.Pending {
		return
	}
	if err := s.restoreSystemProxy(); err != nil {
		s.appendBootErr("上次系统代理恢复未完成，备份已保留: " + err.Error())
		s.mu.Lock()
		s.restoreProxy = false
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.restoreProxy = false
	s.mu.Unlock()
	s.saveAppState()
}

func (s *CoreService) Attach(app *application.App) { s.app = app }

// Shutdown 在应用退出时调用。只有确实是我们开的代理才需要还原，
// 否则会把用户原本正在用的代理设置一并抹掉。
//
// 退出阶段的恢复失败无法阻止进程结束，但备份与 Pending 标记必须保留，
// 下次启动会优先重试，避免网络配置永久停留在死端口。
func (s *CoreService) Shutdown() {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()

	s.mu.Lock()
	s.shuttingDown = true
	wd := s.watchdog
	mgr := s.mgr
	api := s.api
	s.mu.Unlock()

	// 退出期间绝不允许看门狗再拉起内核。
	if wd != nil {
		wd.Stop()
	}

	// 关闭 afterStart 入口、取消当前代际，并等待已进入执行阶段的任务。
	// 不能只取消 context：注册表/代理副作用一旦开始，必须等它结束。
	s.invalidateKernelGeneration()
	s.waitAfterTasks(true)

	if err := s.restoreSystemProxy(); err != nil {
		s.dbg("shutdown: restore system proxy failed, backup kept: %v", err)
	}
	// TUN 已关闭但用户原始代理尚未恢复成功时，退出前再试一次。
	if err := s.retryTunProxyRestore(); err != nil {
		s.dbg("shutdown: restore TUN proxy snapshot failed, snapshot kept: %v", err)
	}
	if err := s.restoreWinHTTPIfPending(); err != nil {
		s.dbg("shutdown: restore WinHTTP failed, backup kept: %v", err)
	}
	if api != nil {
		api.CloseIdleConnections()
	}
	if mgr != nil {
		if err := mgr.Close(); err != nil {
			s.dbg("shutdown: close kernel manager failed: %v", err)
		}
	}
}

// ---------- 状态 ----------

func (s *CoreService) Status() AppStatus {
	s.mu.RLock()
	mixed, apiPort, proxyOn, bootErr, tunOn, mode := s.mixedPort, s.apiPort, s.proxyOn, s.bootErr, s.tunOn, s.mode
	s.mu.RUnlock()
	if mode == "" {
		mode = "rule"
	}

	st := AppStatus{
		MixedPort: mixed,
		APIPort:   apiPort,
		ProxyOn:   proxyOn,
		ProxyAddr: fmt.Sprintf("127.0.0.1:%d", mixed),
		Mode:      mode,
		BootErr:   bootErr,
		DataDir:   dataDir(),
		Tun:       tunOn,
		Admin:     s.admin(),
	}
	if s.mgr != nil {
		ks := s.mgr.Status()
		st.State = string(ks.State)
		st.PID = ks.PID
		st.Uptime = ks.Uptime
		st.Error = ks.Error
	}
	if s.api != nil && st.State == "running" {
		st.Version = s.cachedVersion()
	}
	return st
}

// cachedVersion 返回内核版本，最多一分钟查一次。
// 前端每 1.2 秒轮询一次 Status，每次都打 /version 纯属浪费；
// 版本只在升级内核时变化，而升级路径会主动清掉缓存。
//
// 锁只保护缓存字段；HTTP 请求在锁外进行。失败后 10 秒内不再穿透，
// 否则内核僵死（端口不响应）时每 1.2 秒就有一次 2 秒超时排队，
// UI 表现为每两三秒卡一下。
func (s *CoreService) cachedVersion() string {
	s.verMu.Lock()
	if s.verCache != "" && time.Since(s.verCached) < time.Minute {
		v := s.verCache
		s.verMu.Unlock()
		return v
	}
	if s.api == nil {
		v := s.verCache
		s.verMu.Unlock()
		return v
	}
	// 失败退避窗口内直接用旧值，不再发起请求。
	if time.Now().Before(s.verFailUntil) {
		v := s.verCache
		s.verMu.Unlock()
		return v
	}
	// 已有请求在飞：不叠加穿透，直接返回旧值。
	if s.verInflight {
		v := s.verCache
		s.verMu.Unlock()
		return v
	}
	s.verInflight = true
	s.verMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := s.api.Version(ctx)

	s.verMu.Lock()
	s.verInflight = false
	if err == nil {
		s.verCache = resp.Version
		s.verCached = time.Now()
		s.verFailUntil = time.Time{}
	} else {
		s.verFailUntil = time.Now().Add(10 * time.Second)
	}
	v := s.verCache
	s.verMu.Unlock()
	return v
}

func (s *CoreService) clearVersionCache() {
	s.verMu.Lock()
	s.verCache = ""
	s.verCached = time.Time{}
	s.verFailUntil = time.Time{}
	s.verMu.Unlock()
}

// ---------- 内核控制 ----------

func (s *CoreService) StartKernel() error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()

	if s.Quitting() || s.IsShuttingDown() {
		return fmt.Errorf("程序正在退出，拒绝启动内核")
	}
	if s.mgr == nil {
		return fmt.Errorf("内核管理器未初始化")
	}

	// 已在运行/启动中时不要使当前代际失效，否则会打断正在执行的
	// afterStart 端口校正。由 Manager 做最终的原子状态检查。
	switch s.mgr.Status().State {
	case kernel.StateRunning, kernel.StateStarting:
		return fmt.Errorf("%w（当前状态 %s）", kernel.ErrAlreadyRunning, s.mgr.Status().State)
	case kernel.StateStopping:
		return kernel.ErrLifecycleBusy
	}

	// 新启动前先让旧代际失效，并等待旧 afterStart 任务退出。
	s.invalidateKernelGeneration()
	s.waitAfterTasks(false)

	confPath, err := configgen.Write(dataDir(), s.options())
	if err != nil {
		return err
	}
	if err := s.mgr.Start(confPath); err != nil {
		return err
	}

	gen, genCtx := s.beginKernelGeneration()
	s.clearVersionCache()
	s.invalidateConnCache()
	s.resumeWatchdog()
	s.afterStart(gen, genCtx)
	return nil
}

func (s *CoreService) StopKernel() error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()

	if pc, file, line, ok := runtime.Caller(1); ok {
		fn := runtime.FuncForPC(pc)
		name := "?"
		if fn != nil {
			name = fn.Name()
		}
		s.dbg("StopKernel <- %s (%s:%d)", name, filepath.Base(file), line)
	}

	// 先使代际失效并等待旧异步任务退出，避免 afterStart 在代理恢复后
	// 又把代理打开。等待结束前不停止内核，状态保持一致。
	s.invalidateKernelGeneration()
	s.waitAfterTasks(false)

	if s.mgr == nil {
		return nil
	}
	// 先恢复系统代理，避免关了内核还挂着代理导致断网。
	// 恢复失败时必须中止停止流程：此时内核还在运行，代理仍可用；
	// 强行停内核只会留下一个指向死端口的系统代理。
	if err := s.SetSystemProxy(false); err != nil {
		// 内核仍在运行，恢复一个新的代际让端口/代理校正任务继续工作。
		gen, genCtx := s.beginKernelGeneration()
		s.afterStart(gen, genCtx)
		return fmt.Errorf("无法恢复系统代理，已中止停止内核: %w", err)
	}
	s.clearVersionCache()
	s.invalidateConnCache()
	if s.api != nil {
		s.api.CloseIdleConnections()
	}
	if err := s.mgr.Stop(); err != nil {
		return err
	}
	// 用户主动停止内核后，看门狗不得再把内核拉起来。
	s.pauseWatchdog()
	return nil
}

func (s *CoreService) RestartKernel() error {
	return s.restartKernel(true)
}

// restartKernel 的 manual 为 false 时表示由看门狗触发，不能清零失败计数，
// 否则「启动即崩」会因每次重启都清零而无限重试。
func (s *CoreService) restartKernel(manual bool) error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()

	if s.Quitting() || s.IsShuttingDown() {
		return fmt.Errorf("程序正在退出，取消重启")
	}
	if s.mgr == nil {
		return fmt.Errorf("内核管理器未初始化")
	}
	// 记录触发方：内核反复重启时，只有调用栈能说明是谁在重启它。
	if pc, file, line, ok := runtime.Caller(1); ok {
		fn := runtime.FuncForPC(pc)
		name := "?"
		if fn != nil {
			name = fn.Name()
		}
		s.dbg("RestartKernel <- %s (%s:%d)", name, filepath.Base(file), line)
	}

	// Restart 是完整生命周期事务：先取消旧代际并等待异步任务，
	// 再由 Manager 串行完成 Stop + Start。
	s.invalidateKernelGeneration()
	s.waitAfterTasks(false)

	confPath, err := configgen.Write(dataDir(), s.options())
	if err != nil {
		return err
	}
	if err := s.mgr.Restart(confPath); err != nil {
		return err
	}

	gen, genCtx := s.beginKernelGeneration()
	s.clearVersionCache()
	s.invalidateConnCache()
	if s.api != nil {
		s.api.CloseIdleConnections()
	}
	if manual {
		s.resumeWatchdog()
	}
	s.afterStart(gen, genCtx)
	return nil
}

// ---------- 系统代理 ----------

func (s *CoreService) proxyOps() systemProxyOps {
	if s.sys.Current != nil {
		return s.sys
	}
	return defaultSystemProxyOps()
}

func (s *CoreService) proxyStatePath() string {
	return filepath.Join(dataDir(), proxyStateFile)
}

// captureProxySnapshot 记录当前注册表状态，作为接管前的还原点。
func (s *CoreService) captureProxySnapshot(addr string) proxyBackup {
	ops := s.proxyOps()
	srv, enabled := ops.Current()
	return proxyBackup{
		Addr:          addr,
		Server:        srv,
		Override:      ops.Override(),
		AutoConfigURL: ops.AutoConfigURL(),
		Enabled:       enabled,
		Saved:         true,
	}
}

// errProxyStale 表示本次代理事务属于已经失效的内核代际，必须放弃。
var errProxyStale = errors.New("启动代际已失效，放弃系统代理操作")

// errTUNRestoreFailed 标记"切 TUN 前恢复系统代理失败"。这类失败必须保留
// 恢复事务写下的 Pending 备份，不能像普通回滚那样把内存备份还原成旧值。
var errTUNRestoreFailed = errors.New("切换 TUN 前恢复系统代理失败")

// errTUNSnapshotSaveFailed 标记"开 TUN 前无法把系统代理快照落盘"。
// 这属于必须中止的前置条件：没有恢复依据就绝不能关闭用户的系统代理。
var errTUNSnapshotSaveFailed = errors.New("保存 TUN 系统代理快照失败")

// errTUNRollbackFailed 标记"开 TUN 前置操作失败，且注册表回滚也失败"。
// 此时必须保留快照并置 Pending，交给下次启动恢复。
var errTUNRollbackFailed = errors.New("切换 TUN 失败且注册表回滚失败")

// withProxyTx 是所有系统代理事务的唯一入口：先取 proxyMu，再校验代际，
// 最后执行注册表 I/O。生命周期操作（Stop/Restart/Shutdown）在 proxyMu
// 之外先失效代际，因此：
//   - 事务已持有 proxyMu：它先完成，随后生命周期操作再还原，最终状态正确；
//   - 事务在失效后才拿到 proxyMu：代际校验失败，直接放弃，不会写注册表。
//
// 这消除了"检查 generation 通过 → Stop 失效代际 → 事务仍写入"的窗口。
func (s *CoreService) withProxyTx(gen uint64, ctx context.Context, fn func() error) error {
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	if gen != 0 {
		if ctx == nil || !s.generationCurrent(gen, ctx) {
			return errProxyStale
		}
	}
	return fn()
}

// SetSystemProxy 是用户可见的开关，必须与其他代理事务串行。
func (s *CoreService) SetSystemProxy(on bool) error {
	return s.withProxyTx(0, nil, func() error { return s.setSystemProxyLocked(on, nil) })
}

// setSystemProxyForGeneration 负责启动后恢复接管状态。genOK 用于在真正
// 写注册表前再次确认代际仍然有效，避免 Stop 已生效后又被旧任务打开。
func (s *CoreService) setSystemProxyForGeneration(gen uint64, ctx context.Context) error {
	genOK := func() bool { return s.generationCurrent(gen, ctx) }
	return s.withProxyTx(gen, ctx, func() error { return s.setSystemProxyLocked(true, genOK) })
}

// setSystemProxyLocked 的调用方必须已持有 proxyMu。
// genOK 为 nil 表示用户操作，不做代际校验。
func (s *CoreService) setSystemProxyLocked(on bool, genOK func() bool) error {
	ops := s.proxyOps()
	s.mu.RLock()
	addr := fmt.Sprintf("127.0.0.1:%d", s.mixedPort)
	s.mu.RUnlock()

	if on {
		if s.IsShuttingDown() || s.Quitting() {
			return fmt.Errorf("程序正在退出，拒绝开启系统代理")
		}
		if !s.kernelRunning() && s.mgr != nil {
			return fmt.Errorf("请先启动内核再开启系统代理")
		}
		// TUN 已经在 IP 层接管全部流量，这时再开系统代理等于代理两遍。
		// 界面里的开关会禁用，但托盘菜单里的没禁，所以这里也必须拦一道。
		s.mu.RLock()
		tun := s.tunOn
		tunChanging := s.tunChanging
		bk := s.backup
		s.mu.RUnlock()
		if tunChanging {
			// TUN 正在切换：此刻注册表可能已被关闭，但 tunOn 尚未提交。
			// 必须拒绝，否则改造完成后会出现 TUN 与系统代理同时接管。
			return fmt.Errorf("TUN 正在切换，请稍后重试")
		}
		if tun {
			return fmt.Errorf("TUN 已开启，正在接管全部流量，请先关闭 TUN")
		}
		if bk.Saved && bk.Pending {
			return fmt.Errorf("上次系统代理恢复尚未完成，请先重试恢复或以管理员身份重启")
		}
		if !bk.Saved {
			bk = s.captureProxySnapshot(addr)
			// 备份文件丢失但注册表仍指向本程序端口：这不是一份可还原的
			// "原始配置"，而是上次崩溃留下的死代理。直接关掉，避免把它
			// 当成用户原配置保存，导致以后永远还原到死端口。
			if bk.Enabled && strings.EqualFold(bk.Server, addr) {
				_ = ops.Disable()
				return fmt.Errorf("检测到系统代理仍指向本程序但备份已丢失，已关闭遗留代理，请重新开启")
			}
		} else {
			bk.Addr = addr
		}

		// 代际在等待注册表写入前可能已失效（Stop 已返回），必须再确认一次。
		if genOK != nil && !genOK() {
			return errProxyStale
		}

		// 接管前必须先把"还原依据 + 恢复中标记"落盘。这样即使进程在
		// 写注册表与落盘之间被强制终止，启动侧的 recoverPendingProxyRestore
		// 也会按 Pending 把注册表还原成用户原配置，而不会留下一个指向
		// 本程序死端口、磁盘上却没有任何还原依据的代理。
		bk.Pending = true
		bk.PendingServer = bk.Server
		if err := s.persistProxyState(bk); err != nil {
			// 磁盘没有可用依据，注册表也不能停在我们写了一半的状态。
			_ = s.applyProxySnapshot(bk)
			_ = removeProxyState(s.proxyStatePath())
			return fmt.Errorf("保存系统代理备份失败: %w", err)
		}
		if err := ops.Enable(addr); err != nil {
			// 写了一半也要尽量把注册表拉回原状，不能留下半接管状态。
			_ = s.applyProxySnapshot(bk)
			_ = removeProxyState(s.proxyStatePath())
			return fmt.Errorf("开启系统代理失败: %w", err)
		}
		// PAC 优先级高于手动代理，接管时必须移除，否则我们的地址根本不生效。
		// 原地址已经记在 backup 里，关闭代理时再写回去。
		if err := ops.ClearAutoConfigURL(); err != nil {
			_ = s.applyProxySnapshot(bk)
			_ = removeProxyState(s.proxyStatePath())
			return fmt.Errorf("清除系统 PAC 设置失败: %w", err)
		}

		if genOK != nil && !genOK() {
			// 已被 Stop 抢走代际：把刚写进去的接管撤销，回到原始状态。
			_ = s.applyProxySnapshot(bk)
			_ = removeProxyState(s.proxyStatePath())
			return errProxyStale
		}
		// 接管成功：清掉恢复中标记，用最终备份覆盖一次。
		// 这里失败同样按"接管失败"回滚——绝不能把 Pending 留在盘上，
		// 否则 UI 会一直报"上次系统代理恢复尚未完成"。
		bk.Pending = false
		if err := s.persistProxyState(bk); err != nil {
			_ = s.applyProxySnapshot(bk)
			_ = removeProxyState(s.proxyStatePath())
			return fmt.Errorf("保存系统代理备份失败: %w", err)
		}
		s.mu.Lock()
		s.backup = bk
		s.proxyOn = true
		s.mu.Unlock()
		s.saveAppState()

		// 管理员权限下同时接管 WinHTTP，让系统服务 / CLI 也走代理。
		s.takeOverWinHTTP(addr)
		return nil
	}

	if err := s.restoreSystemProxyLocked(); err != nil {
		return err
	}
	if err := s.restoreWinHTTPIfPendingLocked(); err != nil {
		return err
	}
	s.saveAppState()
	return nil
}

// updateSystemProxyPort 在端口漂移后把接管地址校正到内核真实端口。
// 必须走代理事务锁并重复校验代际，避免 Stop 之后又被旧任务写回。
func (s *CoreService) updateSystemProxyPort(gen uint64, ctx context.Context, port int) error {
	return s.withProxyTx(gen, ctx, func() error {
		s.mu.RLock()
		proxyOn := s.proxyOn
		s.mu.RUnlock()
		// 并发的关闭事务可能已在这之前完成还原（backup 已清、proxyOn=false）。
		// 此时绝不能把旧端口重新写进注册表，否则会留下退出时无法清理的幻影接管。
		if !proxyOn {
			return nil
		}
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		if err := s.proxyOps().Enable(addr); err != nil {
			return err
		}
		s.mu.RLock()
		bk := s.backup
		s.mu.RUnlock()
		if !bk.Saved {
			return nil
		}
		bk.Addr = addr
		if err := s.persistProxyState(bk); err != nil {
			return err
		}
		s.mu.Lock()
		s.backup = bk
		s.mu.Unlock()
		return nil
	})
}

// applyProxySnapshot 把备份里的原始设置写回注册表。
// 每个字段都要写，包括空值：接管时我们覆盖了 Override/PAC，
// 原值为空时也必须显式清空，否则用户的自定义配置会被永久污染。
func (s *CoreService) applyProxySnapshot(bk proxyBackup) error {
	if !bk.Saved {
		return nil
	}
	ops := s.proxyOps()
	var errs []error

	// 逐字段写回，互不干扰。不要用 Enable(addr)：它会顺带覆盖
	// ProxyServer 与 ProxyOverride，用在字段级恢复里会把已恢复的
	// 字段又改回去，也会让"部分恢复"的中间态难以判定。
	errs = append(errs, ops.SetServer(bk.Server))
	errs = append(errs, ops.SetOverride(bk.Override))
	if bk.AutoConfigURL != "" {
		errs = append(errs, ops.SetAutoConfigURL(bk.AutoConfigURL))
	} else {
		errs = append(errs, ops.ClearAutoConfigURL())
	}
	errs = append(errs, ops.SetEnabled(bk.Enabled))

	var filtered []error
	for _, err := range errs {
		if err != nil {
			filtered = append(filtered, err)
		}
	}
	return errors.Join(filtered...)
}

// verifyProxySnapshot 回读注册表，确认恢复动作真的生效。
// 只返回 nil 才算恢复成功，不能凭"写入没报错"就删除备份。
func (s *CoreService) verifyProxySnapshot(bk proxyBackup) error {
	if !bk.Saved {
		return nil
	}
	ops := s.proxyOps()
	cur, enabled := ops.Current()
	if enabled != bk.Enabled {
		return fmt.Errorf("系统代理启用状态不符：期望 %v，实际 %v", bk.Enabled, enabled)
	}
	if bk.Enabled && bk.Server != "" && !strings.EqualFold(cur, bk.Server) {
		return fmt.Errorf("系统代理地址不符：期望 %s，实际 %s", bk.Server, cur)
	}
	if !bk.Enabled && !strings.EqualFold(cur, bk.Server) {
		return fmt.Errorf("系统代理地址未还原：期望 %q，实际 %q", bk.Server, cur)
	}
	if got := ops.Override(); got != bk.Override {
		return fmt.Errorf("代理绕过列表不符")
	}
	if got := ops.AutoConfigURL(); got != bk.AutoConfigURL {
		return fmt.Errorf("PAC 地址不符：期望 %q，实际 %q", bk.AutoConfigURL, got)
	}
	return nil
}

// restoreSystemProxy 把系统代理还原成被接管之前的样子。
// 原本就指向别的代理软件时原样还回去，原本关着才关闭。
//
// 关键前提：只还原「确实是我们接管过」的系统代理。
// 没有接管记录时什么都不做——否则用户机器上正在跑的 Clash Verge、
// v2rayN 之类会被我们顺手关掉，表现为"点了停止内核，整台机器断网"。
func (s *CoreService) restoreSystemProxy() error {
	return s.withProxyTx(0, nil, s.restoreSystemProxyLocked)
}

// restoreSystemProxyLocked 的调用方必须已持有 proxyMu。
func (s *CoreService) restoreSystemProxyLocked() error {
	s.mu.RLock()
	bk := s.backup
	s.mu.RUnlock()
	if !bk.Saved {
		var err error
		bk, err = readProxyState()
		if err != nil {
			return fmt.Errorf("系统代理备份损坏，已保留原文件: %w", err)
		}
	}
	if !bk.Saved {
		return nil
	}
	return s.restoreProxyTransactionLocked(bk)
}

// restoreProxyTransactionLocked 执行一次完整的还原事务：
//
//	判定是否仍属于本程序 → 落盘 Pending → 写注册表 → 回读校验 → 删除备份 → 提交内存
//
// 任何一步失败都保留磁盘与内存里的还原依据，并保持 Pending，供下次启动重试。
// 调用方必须已持有 proxyMu。
func (s *CoreService) restoreProxyTransactionLocked(bk proxyBackup) error {
	if !bk.Saved {
		return nil
	}
	ops := s.proxyOps()

	// 上一次恢复失败后重试，或普通关闭路径，都可能遇到接管期间
	// 用户/外部软件已经重新设置了代理。此时绝不能把我们的旧快照
	// 覆盖回去——先判定当前注册表是否仍属于本程序的接管/恢复过程，
	// 不属于就放弃还原，不能覆盖用户的新设置。
	// 本程序当前端口的地址也算"我们"：端口迁移后内存里的 Addr
	// 可能短暂落后于注册表（reconcile 校正先落盘后提交内存）。
	s.mu.RLock()
	want := fmt.Sprintf("127.0.0.1:%d", s.mixedPort)
	s.mu.RUnlock()
	if cur, _ := ops.Current(); !proxyStillOurs(bk, cur) && !strings.EqualFold(cur, want) {
		s.dbg("系统代理已被外部修改为 %q，放弃还原", cur)
		s.relinquishProxyLocked(bk)
		return nil
	}

	// 1) 先把"恢复中"落盘。这样即使恢复过程中崩溃，下次启动也只会
	//    重试恢复，而不会把旧端口当成仍然有效的接管。
	bk.Pending = true
	cur, _ := ops.Current()
	bk.PendingServer = cur
	if err := s.persistProxyState(bk); err != nil {
		return fmt.Errorf("标记系统代理待恢复失败: %w", err)
	}
	s.mu.Lock()
	s.backup = bk
	s.mu.Unlock()

	// 2) 写回原始设置：所有注册表写入错误都必须暴露，不能当作成功。
	if err := s.applyProxySnapshot(bk); err != nil {
		return fmt.Errorf("恢复系统代理失败（备份已保留）: %w", err)
	}
	// 3) 回读校验：不能凭"写入没报错"就删除还原点。
	if err := s.verifyProxySnapshot(bk); err != nil {
		return fmt.Errorf("恢复系统代理后校验失败（备份已保留）: %w", err)
	}
	// 4) 校验通过后才删除备份。删除失败必须报错并保留内存里的恢复依据，
	//    否则下次启动会失去"该还原成什么"的信息。
	if err := removeProxyState(s.proxyStatePath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除系统代理备份失败（恢复已完成，下次将继续校验）: %w", err)
	}

	// 5) 提交内存状态。
	s.mu.Lock()
	s.backup = proxyBackup{}
	s.proxyOn = false
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// proxyStillOurs 判断注册表当前地址是否仍可能是本程序接管/恢复过程中的值。
// 已知值包括：本程序端口、用户原始地址、上次恢复开始时的地址。
// 除此之外的非空地址说明外部已经接管，继续还原会覆盖用户的新设置。
func proxyStillOurs(bk proxyBackup, cur string) bool {
	if cur == "" {
		return true
	}
	for _, known := range []string{bk.Addr, bk.Server, bk.PendingServer} {
		if known != "" && strings.EqualFold(cur, known) {
			return true
		}
	}
	return false
}

// relinquishProxyLocked 放弃接管：不写注册表，只撤掉本地还原点。
// 这是"外部已经接管"的主动让步，不是恢复失败，因此可以清空内存备份；
// 如果磁盘备份删不掉，就把它标记为 Pending，确保下次一定先做外部判定。
func (s *CoreService) relinquishProxyLocked(bk proxyBackup) {
	if err := removeProxyState(s.proxyStatePath()); err != nil && !os.IsNotExist(err) {
		s.dbg("放弃接管时删除备份失败，将标记 Pending 供下次判定: %v", err)
		bk.Pending = true
		if err := s.persistProxyState(bk); err != nil {
			s.dbg("放弃接管后写入 Pending 标记失败: %v", err)
		}
	}
	s.mu.Lock()
	s.backup = proxyBackup{}
	s.proxyOn = false
	s.restoreProxy = false
	s.mu.Unlock()
	s.saveAppState()
}

// takeOverWinHTTP 备份并接管 WinHTTP 代理。WinHTTP 是机器级设置，
// 只有管理员权限才能写；普通权限下直接跳过，不影响 WinINET 系统代理。
func (s *CoreService) takeOverWinHTTP(addr string) {
	if !s.admin() {
		return
	}
	ops := s.proxyOps()

	s.mu.RLock()
	pending := s.winHTTPPending
	s.mu.RUnlock()
	if pending {
		// 上次的备份还没还原，绝不能覆盖；只把地址更新到当前端口。
		if err := ops.EnableWinHTTP(addr); err != nil {
			s.dbg("WinHTTP enable failed: %v", err)
		}
		return
	}

	raw, err := ops.WinHTTPRaw()
	if err != nil {
		s.dbg("WinHTTP backup failed: %v", err)
		return
	}
	if err := ops.EnableWinHTTP(addr); err != nil {
		s.dbg("WinHTTP enable failed: %v", err)
		return
	}

	s.mu.Lock()
	s.winHTTPBackup = raw
	s.winHTTPPending = true
	s.mu.Unlock()
	s.saveAppState()
}

// restoreWinHTTPIfPending 在管理员进程里还原 WinHTTP 设置。
// 普通权限下无法写 HKLM，返回错误并保留 pending 状态，等下次提权后继续还原。
func (s *CoreService) restoreWinHTTPIfPending() error {
	return s.withProxyTx(0, nil, s.restoreWinHTTPIfPendingLocked)
}

// restoreWinHTTPIfPendingLocked 的调用方必须已持有 proxyMu。
func (s *CoreService) restoreWinHTTPIfPendingLocked() error {
	s.mu.RLock()
	pending := s.winHTTPPending
	backup := append([]byte(nil), s.winHTTPBackup...)
	s.mu.RUnlock()
	if !pending {
		return nil
	}

	if !s.admin() {
		return fmt.Errorf("WinHTTP 代理设置待还原，需要管理员权限，请以管理员身份重启")
	}
	if err := s.proxyOps().RestoreWinHTTP(backup); err != nil {
		return fmt.Errorf("还原 WinHTTP 设置失败（备份已保留）: %w", err)
	}

	s.mu.Lock()
	s.winHTTPPending = false
	s.winHTTPBackup = nil
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// readProxyState 从磁盘读接管记录。文件不存在返回零值；
// 内容损坏返回错误并保留原文件，避免静默覆盖。
func readProxyState() (proxyBackup, error) {
	b, err := os.ReadFile(filepath.Join(dataDir(), proxyStateFile))
	if err != nil {
		if os.IsNotExist(err) {
			return proxyBackup{}, nil
		}
		return proxyBackup{}, err
	}
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	var st proxyBackup
	if err := json.Unmarshal(b, &st); err != nil {
		return proxyBackup{}, err
	}
	return st, nil
}

func (s *CoreService) persistProxyState(bk proxyBackup) error {
	mb, err := json.Marshal(bk)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.proxyStatePath(), mb, 0o600)
}

// atomicWriteFile 先写同目录临时文件并 Sync，再原子替换目标文件。
// 写一半崩溃时目标文件仍是上一份完整内容，不会留下截断的 JSON。
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	done := false
	defer func() {
		_ = f.Close()
		if !done {
			_ = os.Remove(tmp)
		}
	}()

	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := renameIntoPlace(tmp, path); err != nil {
		return err
	}
	done = true
	return nil
}

// renameIntoPlace 用重试把临时文件替换成目标文件。
//
// Windows 上 os.Rename 会因为目标文件正被杀毒软件/索引服务/其他程序
// 短暂持有而返回 ERROR_SHARING_VIOLATION 或 ERROR_ACCESS_DENIED。
// 这类占用通常几十毫秒就消失；一次失败就放弃会让"保存状态"静默失效，
// 表现为重启后配置回退。短暂重试后再报错，并把真实原因带出去。
func renameIntoPlace(tmp, path string) error {
	delays := []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}
	var err error
	for attempt := 0; ; attempt++ {
		if err = os.Rename(tmp, path); err == nil {
			return nil
		}
		if !isFileBusy(err) || attempt >= len(delays) {
			break
		}
		time.Sleep(delays[attempt])
	}
	if isFileBusy(err) {
		return fmt.Errorf("替换 %s 失败：文件被其他程序占用: %w", path, err)
	}
	return fmt.Errorf("替换 %s 失败: %w", path, err)
}

// isFileBusy 判断重命名失败是否属于"目标文件被占用"这类可重试错误。
func isFileBusy(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return true
	}
	return os.IsPermission(err)
}

// reconcileProxy 让系统代理始终指向内核的真实端口。
//
// 系统代理是注册表里的持久状态，而内核端口会因端口冲突而变。
// 只有“当前地址确实是我们上次写入的地址”才校正；如果用户或外部软件
// 已经把代理改成别的值，必须放弃接管，不能覆盖用户的新配置。
func (s *CoreService) reconcileProxy() {
	_ = s.withProxyTx(0, nil, func() error {
		s.reconcileProxyLocked()
		return nil
	})
}

// reconcileProxyForGeneration 是启动后的校正路径：只有当前代际仍然有效才写注册表。
func (s *CoreService) reconcileProxyForGeneration(gen uint64, ctx context.Context) {
	_ = s.withProxyTx(gen, ctx, func() error {
		s.reconcileProxyLocked()
		return nil
	})
}

// reconcileProxyLocked 的调用方必须已持有 proxyMu。
func (s *CoreService) reconcileProxyLocked() {
	// TUN 正在切换时，注册表与 tunOn 处于中间态，任何"校正"都可能造成双接管。
	s.mu.RLock()
	tunChanging := s.tunChanging
	s.mu.RUnlock()
	if tunChanging {
		return
	}
	// TUN 已接管全部流量时，系统代理必须保持关闭。
	if s.TUNState() {
		return
	}
	// Pending 由启动恢复流程处理，这里不能把它当成有效接管。
	st, err := readProxyState()
	if err != nil {
		s.dbg("read proxy state failed, leave registry untouched: %v", err)
		return
	}
	if !st.Saved {
		return
	}
	if st.Pending {
		// 上次恢复未完成：每次启动/端口校正都重试一次完整事务。
		// 事务内部会先判定注册表是否已被外部接管，因此重试是幂等且安全的。
		s.retryPendingRestoreLocked(st)
		return
	}

	ops := s.proxyOps()
	cur, enabled := ops.Current()
	if !enabled {
		// 用户自己把系统代理关了：完整走一次还原事务（落盘 Pending →
		// 写注册表 → 回读校验 → 删备份），并同步 restoreProxy，
		// 避免下次启动又擅自打开。
		s.retryPendingRestoreLocked(st)
		return
	}

	s.mu.RLock()
	want := fmt.Sprintf("127.0.0.1:%d", s.mixedPort)
	s.mu.RUnlock()
	if !strings.EqualFold(cur, st.Addr) && !strings.EqualFold(cur, want) {
		// 外部软件/用户改了系统代理。以当前注册表为准，放弃我们旧的备份，
		// 否则退出时会把用户的新设置覆盖回接管前的值。
		s.dbg("system proxy changed externally to %s, relinquish takeover", cur)
		s.relinquishProxyLocked(st)
		return
	}

	s.mu.Lock()
	s.proxyOn = true
	s.backup = st
	s.mu.Unlock()

	if strings.EqualFold(cur, want) {
		if st.Addr != want {
			st.Addr = want
			if err := s.persistProxyState(st); err != nil {
				s.dbg("update proxy state failed: %v", err)
			}
		}
		return
	}
	// 注册表指向的是旧端口，校正到当前端口，并更新接管记录。
	if err := ops.Enable(want); err != nil {
		s.dbg("reconcile proxy to %s failed: %v", want, err)
		return
	}
	st.Addr = want
	if err := s.persistProxyState(st); err != nil {
		s.dbg("update proxy state failed: %v", err)
	}
	// 内存备份的 Addr 也要同步成新端口，否则后续还原事务的
	// 归属判定会拿陈旧端口去比对注册表，误判为外部接管。
	s.mu.Lock()
	s.backup = st
	s.mu.Unlock()
}

// retryPendingRestoreLocked 执行一次还原事务并同步内存意图。调用方必须已持有 proxyMu。
func (s *CoreService) retryPendingRestoreLocked(st proxyBackup) {
	if err := s.restoreProxyTransactionLocked(st); err != nil {
		s.dbg("reconcile: 恢复用户原代理设置失败，备份已保留: %v", err)
		s.mu.Lock()
		s.proxyOn = false
		s.restoreProxy = false
		s.mu.Unlock()
		s.saveAppState()
		return
	}
	s.mu.Lock()
	s.restoreProxy = false
	s.mu.Unlock()
	s.saveAppState()
	// 用户手动关掉系统代理时，WinHTTP 也应该跟着还原。
	if err := s.restoreWinHTTPIfPendingLocked(); err != nil {
		s.dbg("WinHTTP restore postponed: %v", err)
	}
}

func (s *CoreService) SystemProxyState() bool {
	_, enabled := s.proxyOps().Current()
	return enabled
}

// ---------- TUN ----------

// SetTUN 开关 TUN 模式。TUN 在 IP 层接管全部流量，
// 是代理"不读系统代理设置"的程序（游戏、UWP、命令行工具）的唯一办法。
func (s *CoreService) SetTUN(on bool) error {
	return s.setTUN(on, s.RestartKernel)
}

// setTUN 把内核重启抽成参数，便于故障注入测试验证回滚路径。
//
// 状态转换（只有实际操作成功后才提交内存状态）：
//
//	关闭 → 开启：恢复并关闭系统代理/WinHTTP → 重启内核(配置含 TUN) → tunOn=true
//	开启 → 关闭：重启内核(配置无 TUN) → tunOn=false → 按需重新接管系统代理
//
// 整个过程中 tunChanging=true，并发的 SetSystemProxy(true) 与 reconcileProxy
// 都会被拒绝/跳过，避免出现"TUN 打开但系统代理也被重新打开"的双接管。
// 注册表部分在 proxyMu 内完成；内核重启不能持有 proxyMu（afterStart 需要它）。
func (s *CoreService) setTUN(on bool, restart func() error) error {
	if on && !s.admin() {
		return fmt.Errorf("开启 TUN 需要管理员权限")
	}
	// TUN 依赖内核本身，内核没跑就开 TUN 只会把系统代理关掉却不接管流量，
	// 结果是"无代理且无 TUN"。必须在改动任何状态之前直接拒绝。
	if on && !s.kernelRunning() {
		return fmt.Errorf("内核未运行，无法开启 TUN，请先启动内核")
	}

	s.mu.Lock()
	if s.tunChanging {
		s.mu.Unlock()
		return fmt.Errorf("TUN 正在切换，请稍后重试")
	}
	s.tunChanging = true
	s.tunTarget = on
	prevTUN := s.tunOn
	prevProxyOn := s.proxyOn
	prevBackup := s.backup
	prevTunPrevProxy := s.tunPrevProxyOn
	s.mu.Unlock()

	// clearChanging 的职责已内联到各成功/失败分支：每个分支都按实际操作结果
	// 决定提交什么状态，避免"提前提交"或"回滚过头"。

	// 记录关闭前的真实注册表状态，失败时用于回滚。
	var previousRegistry proxyBackup
	var afterDisable proxyBackup
	if on {
		prepErr := s.withProxyTx(0, nil, func() error {
			// 1) 确定"用户原始配置"并先落盘。
			//    本程序接管系统代理时，接管备份里保存的就是接管前的原始状态；
			//    直接用它比读当前注册表更准确（当前值可能是我们自己的端口）。
			//    没有接管备份时才读注册表。
			previousRegistry = prevBackup
			if !previousRegistry.Saved {
				previousRegistry = s.captureProxySnapshot("")
			}
			s.mu.Lock()
			s.tunPrevRegistry = previousRegistry
			s.tunAfterDisable = proxyBackup{}
			s.tunProxyPending = false
			s.mu.Unlock()
			if err := s.saveAppStateErr(); err != nil {
				s.mu.Lock()
				s.tunPrevRegistry = proxyBackup{}
				s.mu.Unlock()
				return fmt.Errorf("%w: %v", errTUNSnapshotSaveFailed, err)
			}

			// 2) 快照已在盘上，现在才允许改动注册表。
			//    先还原本程序自己的接管，TUN 已经接管全部出站流量，
			//    系统代理必须完整还原并关闭，否则浏览器会先连本地端口、
			//    再由 TUN 转发一次。
			if prevProxyOn || prevBackup.Saved {
				if err := s.restoreSystemProxyLocked(); err != nil {
					return fmt.Errorf("%w: %v", errTUNRestoreFailed, err)
				}
			}
			if err := s.proxyOps().Disable(); err != nil {
				if rbErr := s.applyProxySnapshot(previousRegistry); rbErr != nil {
					s.dbg("TUN 前置关闭系统代理失败且回滚失败: %v", rbErr)
					return fmt.Errorf("%w: %v", errTUNRollbackFailed, err)
				}
				return fmt.Errorf("关闭系统代理失败，已回滚: %w", err)
			}
			// WinHTTP 也是系统代理类接管，TUN 生效前必须还原，避免双代理。
			if err := s.restoreWinHTTPIfPendingLocked(); err != nil {
				if rbErr := s.applyProxySnapshot(previousRegistry); rbErr != nil {
					s.dbg("TUN 前置还原 WinHTTP 失败且注册表回滚失败: %v", rbErr)
					return fmt.Errorf("%w: %v", errTUNRollbackFailed, err)
				}
				return fmt.Errorf("切换 TUN 前还原 WinHTTP 失败: %w", err)
			}
			// 3) 记录 TUN 生效后注册表的样貌，关 TUN 时据此判断外部改动。
			//    必须在进入内核重启之前落盘：否则"关闭系统代理 → 内核重启"
			//    之间崩溃时，下次启动没有判定依据，只能放弃恢复。
			afterDisable = s.captureProxySnapshot("")
			s.mu.Lock()
			s.tunAfterDisable = afterDisable
			s.mu.Unlock()
			if err := s.saveAppStateErr(); err != nil {
				// 落盘失败：把注册表按实际内容回滚，不能停留在"已关闭"状态。
				if rbErr := s.applyProxySnapshot(previousRegistry); rbErr != nil {
					s.dbg("TUN 前置 afterDisable 落盘失败且回滚失败: %v", rbErr)
					return fmt.Errorf("%w: %v", errTUNRollbackFailed, err)
				}
				s.mu.Lock()
				s.tunPrevRegistry = proxyBackup{}
				s.tunAfterDisable = proxyBackup{}
				s.tunRestoreTxn = nil
				s.tunProxyPending = false
				s.mu.Unlock()
				s.saveAppState()
				return fmt.Errorf("%w: %v", errTUNSnapshotSaveFailed, err)
			}
			return nil
		})
		if prepErr != nil {
			s.mu.Lock()
			s.tunChanging = false
			switch {
			case errors.Is(prepErr, errTUNSnapshotSaveFailed):
				// 还没动注册表，状态原样返回。
				s.proxyOn = prevProxyOn
				s.backup = prevBackup
				s.tunPrevProxyOn = prevTunPrevProxy
			case errors.Is(prepErr, errTUNRestoreFailed):
				// 恢复事务可能已经把 Pending 备份落盘；保留它，交给下次启动重试。
				// 此时不能再声称系统代理仍由本程序接管。
				s.proxyOn = false
				s.tunPrevRegistry = proxyBackup{}
				s.tunAfterDisable = proxyBackup{}
				s.tunRestoreTxn = nil
				s.tunProxyPending = false
			case errors.Is(prepErr, errTUNRollbackFailed):
				// 注册表未能回到原状：保留快照并标记待恢复，下次启动重试。
				s.proxyOn = prevProxyOn
				s.backup = prevBackup
				s.tunPrevProxyOn = prevTunPrevProxy
				s.tunRestoreTxn = nil
				s.tunProxyPending = true
			default:
				// 注册表已回滚到切换前，内存状态也回到切换前。
				s.proxyOn = prevProxyOn
				s.backup = prevBackup
				s.tunPrevProxyOn = prevTunPrevProxy
				s.tunPrevRegistry = proxyBackup{}
				s.tunAfterDisable = proxyBackup{}
				s.tunRestoreTxn = nil
				s.tunProxyPending = false
			}
			s.mu.Unlock()
			s.saveAppState()
			return prepErr
		}
	}

	// 准备段已经把系统代理关掉、把"用户原始配置"落盘。此时内核若已经退出，
	// 绝不能继续提交 tunOn=true：那会留下"无内核 + 系统代理已关 + TUN 显示
	// 开启"的终态，而且再开系统代理会被 TUN 检查直接拒绝。按切换失败处理，
	// 把准备段撤销掉。
	if on && !s.kernelRunning() {
		// 注册表已被准备段关闭，先还回用户原始配置（不能在持 s.mu 时做）。
		rbErr := s.applyProxySnapshot(previousRegistry)
		s.mu.Lock()
		s.tunChanging = false
		s.tunOn = prevTUN
		s.tunPrevProxyOn = prevTunPrevProxy
		s.proxyOn = false
		s.backup = proxyBackup{}
		if rbErr != nil {
			// 注册表没回到原状：保留快照与字段级记录，交给下次启动还原。
			s.tunPrevRegistry = previousRegistry
			s.tunAfterDisable = afterDisable
			s.tunRestoreTxn = &tunRestoreState{Begin: afterDisable, Want: previousRegistry}
			s.tunProxyPending = true
		} else {
			s.tunPrevRegistry = proxyBackup{}
			s.tunAfterDisable = proxyBackup{}
			s.tunRestoreTxn = nil
			s.tunProxyPending = false
		}
		// 内核已停，无法当场重新接管系统代理；把意图留给启动恢复流程。
		s.restoreProxy = prevProxyOn
		s.mu.Unlock()
		if rbErr != nil {
			s.dbg("TUN 切换取消且注册表回滚失败，已标记待恢复: %v", rbErr)
		}
		s.saveAppState()
		return fmt.Errorf("内核已停止，TUN 切换已取消")
	}

	if s.kernelRunning() {
		if err := restart(); err != nil {
			kernelAlive := s.kernelRunning()
			rollbackFailed := false
			s.mu.Lock()
			s.tunChanging = false
			// 只有确认旧内核还活着，才能声称 TUN 仍处于原状态；
			// 内核已经停了就如实记为关闭，不能欺骗 UI。
			s.tunOn = prevTUN && kernelAlive
			s.tunPrevProxyOn = prevTunPrevProxy
			s.proxyOn = false
			s.backup = proxyBackup{}
			// 把"应该恢复系统代理"的意图留给下次启动：
			//   - 关 TUN 失败：TUN 开启时临时关掉的代理还没恢复；
			//   - 开 TUN 失败且内核已死：无法当场重新接管。
			if !on && prevTunPrevProxy {
				s.restoreProxy = true
			} else if on && !kernelAlive {
				s.restoreProxy = prevProxyOn
			}
			s.mu.Unlock()

			if on {
				// 开启失败：把注册表恢复到切换前，能接管就重新接管系统代理。
				switch {
				case prevProxyOn && kernelAlive:
					if e := s.SetSystemProxy(true); e != nil {
						s.dbg("TUN rollback re-enable proxy failed: %v", e)
						if rbErr := s.applyProxySnapshot(prevBackup); rbErr != nil {
							s.dbg("TUN rollback apply proxy snapshot failed: %v", rbErr)
							rollbackFailed = true
						}
					}
				case kernelAlive:
					if rbErr := s.applyProxySnapshot(previousRegistry); rbErr != nil {
						s.dbg("TUN rollback restore previous registry failed: %v", rbErr)
						rollbackFailed = true
					}
				default:
					// 内核已停：绝不能留下指向死端口的系统代理。
					if rbErr := s.applyProxySnapshot(prevBackup); rbErr != nil {
						s.dbg("TUN rollback apply dead-port snapshot failed: %v", rbErr)
						rollbackFailed = true
					}
				}
			}

			s.mu.Lock()
			if on {
				if rollbackFailed {
					// 注册表没回到原状：保留快照并标记待恢复，下次启动重试。
					s.tunProxyPending = true
				} else {
					s.tunPrevRegistry = proxyBackup{}
					s.tunAfterDisable = proxyBackup{}
					s.tunRestoreTxn = nil
					s.tunProxyPending = false
				}
			} else if s.tunOn {
				// 内核还活着，TUN 仍然生效：快照必须保留给下次关闭使用。
				s.tunProxyPending = false
			} else {
				// 内核已死，TUN 实际未生效：标记待恢复，下次启动还原原始代理。
				s.tunProxyPending = true
			}
			s.mu.Unlock()
			s.saveAppState()
			return fmt.Errorf("切换失败，已回滚: %w", err)
		}
	}

	if on {
		// 重启成功：现在才提交"TUN 已生效"。
		s.mu.Lock()
		s.tunChanging = false
		s.tunOn = true
		s.proxyOn = false
		s.backup = proxyBackup{}
		// 只有"本来由我们接管"的系统代理才在关闭 TUN 后自动恢复。
		s.tunPrevProxyOn = prevProxyOn
		// 快照在改注册表之前已落盘；这里补齐"TUN 生效后"的样貌。
		s.tunPrevRegistry = previousRegistry
		s.tunAfterDisable = afterDisable
		s.tunRestoreTxn = nil
		s.tunProxyPending = false
		s.mu.Unlock()
		s.saveAppState()
		return nil
	}

	// 关闭 TUN 成功：先提交 tunOn=false。快照暂时保留，恢复成功后才删除。
	s.mu.Lock()
	s.tunChanging = false
	s.tunOn = false
	wantProxy := s.tunPrevProxyOn
	s.tunPrevProxyOn = false
	prevRegistry := s.tunPrevRegistry
	after := s.tunAfterDisable
	s.mu.Unlock()
	s.saveAppState()

	if wantProxy {
		// 原本由本程序接管：恢复接管即可，外部快照不再需要。
		//
		// 关键：重新接管时必须沿用 tunPrevRegistry 里的用户原始四字段作为
		// 新备份。若交给 SetSystemProxy 重新捕获，读到的是 TUN 期间被我们
		// 关闭后的注册表（Enabled=false），用户之后关闭代理就会被还原成
		// 关闭状态，原始配置永久丢失。
		if prevRegistry.Saved {
			s.mu.Lock()
			s.backup = prevRegistry
			s.proxyOn = false
			s.mu.Unlock()
		}
		if s.kernelRunning() {
			if err := s.SetSystemProxy(true); err != nil {
				s.mu.Lock()
				s.restoreProxy = true
				s.mu.Unlock()
				if clrErr := s.clearTunSnapshot(); clrErr != nil {
					s.dbg("TUN 关闭后删除代理快照失败: %v", clrErr)
				}
				return fmt.Errorf("TUN 已关闭，但恢复系统代理失败: %w", err)
			}
			if err := s.clearTunSnapshot(); err != nil {
				return fmt.Errorf("TUN 已关闭，但删除代理快照失败: %w", err)
			}
			return nil
		}
		// 内核没在跑就无法当场接管；把意图写入启动恢复流程。
		s.mu.Lock()
		s.restoreProxy = true
		s.mu.Unlock()
		if err := s.clearTunSnapshot(); err != nil {
			return fmt.Errorf("TUN 已关闭，但删除代理快照失败: %w", err)
		}
		return nil
	}

	// 恢复用户原始（外部）代理：判定外部改动 → 落盘 Pending → 写入 →
	// 回读校验 → 成功才删除快照。失败保留快照并置 Pending，下次启动重试。
	if err := s.withProxyTx(0, nil, func() error {
		return s.restoreTunExternalProxyLocked(prevRegistry, after)
	}); err != nil {
		return fmt.Errorf("TUN 已关闭，但恢复原始系统代理失败: %w", err)
	}
	return nil
}

// clearTunSnapshot 清除 TUN 外部代理快照与恢复记录并落盘。
// 仅在确认无需恢复或恢复成功后调用。返回错误表示"注册表已恢复但删除依据失败"，
// 调用方必须如实上报；落盘失败时把内存状态整体回滚，否则会丢失恢复依据。
func (s *CoreService) clearTunSnapshot() error {
	s.mu.Lock()
	prev, after := s.tunPrevRegistry, s.tunAfterDisable
	txn := s.tunRestoreTxn
	pending := s.tunProxyPending
	s.tunPrevRegistry = proxyBackup{}
	s.tunAfterDisable = proxyBackup{}
	s.tunRestoreTxn = nil
	s.tunProxyPending = false
	s.mu.Unlock()

	if err := s.saveAppStateErr(); err != nil {
		s.mu.Lock()
		s.tunPrevRegistry = prev
		s.tunAfterDisable = after
		s.tunRestoreTxn = txn
		s.tunProxyPending = pending
		s.mu.Unlock()
		return err
	}
	return nil
}

// errTunNoBasis 表示缺少"当前注册表是否被用户改过"的判定依据
// （如 afterDisable 未落盘、旧版本遗留的 Pending 没有字段级记录）。
// 此时绝不能覆盖当前注册表，只能放弃自动还原并提示用户。
var errTunNoBasis = errors.New("缺少 TUN 代理恢复的判定依据")

// restoreTunExternalProxyLocked 把 TUN 之前的用户系统代理还回去。
// 调用方必须持有 proxyMu。返回 nil 表示已恢复、无需恢复或已主动放弃。
//
// PAC-only（ProxyEnable=1、ProxyServer 为空、AutoConfigURL 有值）同样走这里，
// 不能以 Server 非空作为能否恢复的前提。
func (s *CoreService) restoreTunExternalProxyLocked(prev, after proxyBackup) error {
	if !prev.Saved {
		s.mu.Lock()
		s.tunProxyPending = false
		s.tunRestoreTxn = nil
		s.mu.Unlock()
		return nil
	}
	ops := s.proxyOps()

	s.mu.RLock()
	pending := s.tunProxyPending
	txn := s.tunRestoreTxn
	s.mu.RUnlock()

	if pending {
		// 恢复已经开始过：注册表里可能同时存在"程序写入的目标值"
		// 和"用户后来设置的新值"。没有字段级记录就无法区分，绝不覆盖。
		if txn == nil {
			_ = s.clearTunSnapshot()
			return fmt.Errorf("%w: 上次恢复缺少字段级记录，已放弃自动还原以免覆盖用户设置", errTunNoBasis)
		}
		if field, cur := tunRestoreUserChanged(ops, *txn); field != "" {
			s.dbg("TUN 代理重试时检测到用户新设置的 %s=%q，放弃还原", field, cur)
			_ = s.clearTunSnapshot()
			return nil
		}
	} else {
		// 首次尝试：必须有 afterDisable 才能判断 TUN 期间是否被外部修改。
		// 缺失时直接覆盖风险过高，放弃并交给用户确认。
		if !after.Saved {
			_ = s.clearTunSnapshot()
			return fmt.Errorf("%w: afterDisable 缺失，已放弃自动还原以免覆盖当前代理", errTunNoBasis)
		}
		cur, enabled := ops.Current()
		if tunRegistryChangedExternally(after, cur, enabled, ops.Override(), ops.AutoConfigURL()) {
			s.dbg("TUN 期间系统代理已被外部修改（current=%q enabled=%v），放弃还原旧快照", cur, enabled)
			_ = s.clearTunSnapshot()
			return nil
		}
		// 开始恢复前注册表就是 after 描述的样貌，把它记为 Begin。
		txn = &tunRestoreState{Begin: after, Want: prev}
	}

	// 1) 先落盘 Pending + 字段级记录：恢复过程中崩溃，下次仍能判定。
	s.mu.Lock()
	s.tunProxyPending = true
	s.tunRestoreTxn = txn
	s.mu.Unlock()
	if err := s.saveAppStateErr(); err != nil {
		return fmt.Errorf("标记 TUN 原始代理待恢复失败: %w", err)
	}
	// 2) 写入 + 回读校验：不能凭"写入没报错"就删除快照。
	if err := s.applyProxySnapshot(prev); err != nil {
		return fmt.Errorf("写入原始系统代理失败（快照已保留）: %w", err)
	}
	if err := s.verifyProxySnapshot(prev); err != nil {
		return fmt.Errorf("原始系统代理回读校验失败（快照已保留）: %w", err)
	}
	// 3) 校验通过才删除快照与恢复记录。
	if err := s.clearTunSnapshot(); err != nil {
		return fmt.Errorf("删除 TUN 系统代理快照失败（恢复已完成，下次将继续校验）: %w", err)
	}
	return nil
}

// tunRestoreUserChanged 逐字段判定当前注册表是否被用户/第三方改写。
//
// 每个字段允许两种值：程序目标值（Want）与恢复开始前的值（Begin）。
// 出现第三种值即视为用户新设置，必须停止恢复。
// 返回被改写的字段名与当前值；字段名为空表示可以安全继续。
func tunRestoreUserChanged(ops systemProxyOps, txn tunRestoreState) (string, string) {
	cur, enabled := ops.Current()
	if enabled != txn.Want.Enabled && enabled != txn.Begin.Enabled {
		return "ProxyEnable", fmt.Sprintf("%v", enabled)
	}
	if !strings.EqualFold(cur, txn.Want.Server) && !strings.EqualFold(cur, txn.Begin.Server) {
		return "ProxyServer", cur
	}
	override := ops.Override()
	if override != txn.Want.Override && override != txn.Begin.Override {
		return "ProxyOverride", override
	}
	pac := ops.AutoConfigURL()
	if pac != txn.Want.AutoConfigURL && pac != txn.Begin.AutoConfigURL {
		return "AutoConfigURL", pac
	}
	return "", ""
}

// tunRegistryChangedExternally 判断 TUN 生效后注册表是否被外部程序改动。
// after 是 TUN 生效瞬间的样貌（此时系统代理已被我们关闭）。
func tunRegistryChangedExternally(after proxyBackup, cur string, enabled bool, override, pac string) bool {
	if enabled != after.Enabled {
		return true
	}
	if !strings.EqualFold(cur, after.Server) {
		return true
	}
	if override != after.Override {
		return true
	}
	if pac != after.AutoConfigURL {
		return true
	}
	return false
}

// retryTunProxyRestore 处理"TUN 已关闭但原始系统代理未恢复成功"的遗留状态。
// TUN 仍生效时不做任何事：提前打开系统代理会形成双代理。
func (s *CoreService) retryTunProxyRestore() error {
	s.mu.RLock()
	prev := s.tunPrevRegistry
	after := s.tunAfterDisable
	pending := s.tunProxyPending
	tunOn := s.tunOn
	s.mu.RUnlock()
	if !prev.Saved || tunOn {
		return nil
	}
	if !pending {
		// 快照存在但未标记 Pending：说明上次在提交 tunOn=false 后、
		// 标记 Pending 之前崩溃，这里同样需要恢复。
		s.dbg("检测到未完成的 TUN 系统代理快照，启动时补做恢复")
	}
	return s.withProxyTx(0, nil, func() error {
		return s.restoreTunExternalProxyLocked(prev, after)
	})
}

func (s *CoreService) TUNState() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tunOn
}

// ProxyEnabled 给托盘菜单读当前状态（菜单项需要在打开时知道勾没勾）。
func (s *CoreService) ProxyEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.proxyOn
}

// Quitting 标记"用户是从托盘菜单主动退出的"，此时窗口关闭不再拦截。
func (s *CoreService) Quitting() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.quitting
}

// IsShuttingDown 表示 Shutdown 已开始，任何新的生命周期操作都应拒绝。
func (s *CoreService) IsShuttingDown() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.shuttingDown
}

func (s *CoreService) MarkQuitting() {
	s.mu.Lock()
	s.quitting = true
	wd := s.watchdog
	s.mu.Unlock()
	// 先停自动恢复，避免退出过程中内核被重新拉起。
	if wd != nil {
		wd.Stop()
	}
	// 取消正在执行的 afterStart；Shutdown 还会等待它真正结束。
	s.invalidateKernelGeneration()
}

// ---------- 配置备份 ----------

// ConfigBundle 导出的配置包。只含用户配置，不含流量历史等运行数据。
type ConfigBundle struct {
	Version      int               `json:"version"`
	ExportedAt   int64             `json:"exportedAt"`
	Subs         []subMeta         `json:"subs"`
	ProcRules    map[string]string `json:"procRules"`
	Ignored      []string          `json:"ignored"`
	SmartRouting bool              `json:"smartRouting,omitempty"`
	SiteRules    []SiteRule        `json:"siteRules,omitempty"`
}

// ExportConfig 导出配置为 JSON 字符串，供前端保存成文件。
func (s *CoreService) ExportConfig() (string, error) {
	s.mu.RLock()
	// Marshal 在锁外进行，subs 切片与 procRules map 都必须先拷贝：
	// 共享引用会与并发写构成数据竞争（map 并发读写会直接 panic）。
	bundle := ConfigBundle{
		Version:      1,
		ExportedAt:   time.Now().Unix(),
		Subs:         append([]subMeta(nil), s.subs...),
		ProcRules:    make(map[string]string, len(s.procRules)),
		SmartRouting: s.smartRouting,
		SiteRules:    append([]SiteRule(nil), s.siteRules...),
	}
	for k, v := range s.procRules {
		bundle.ProcRules[k] = v
	}
	for k, v := range s.ignored {
		if v {
			bundle.Ignored = append(bundle.Ignored, k)
		}
	}
	s.mu.RUnlock()

	data, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ImportConfig 从 JSON 导入配置。会覆盖当前订阅与进程规则。
func (s *CoreService) ImportConfig(jsonStr string) error {
	var bundle ConfigBundle
	if err := json.Unmarshal([]byte(jsonStr), &bundle); err != nil {
		return fmt.Errorf("配置格式不正确: %w", err)
	}
	if bundle.Version != 1 {
		return fmt.Errorf("不支持的配置版本: %d", bundle.Version)
	}

	rules, migrated := normalizeProcRules(bundle.ProcRules)
	s.mu.Lock()
	s.subs = bundle.Subs
	s.procRules = rules
	s.smartRouting = bundle.SmartRouting
	s.siteRules = normalizeSiteRuleList(bundle.SiteRules)
	s.ignored = make(map[string]bool)
	for _, n := range bundle.Ignored {
		s.ignored[n] = true
	}
	s.mu.Unlock()
	if migrated {
		s.dbg("导入的进程规则已迁移为路径/名称身份键（%d 条）", len(rules))
	}
	if err := s.persistSiteRules(s.SiteRules()); err != nil {
		return fmt.Errorf("配置已导入，但保存网站规则失败: %w", err)
	}

	s.saveSubs()
	s.saveAppState()

	// 导入的进程分流规则必须立刻落进 provider 文件并重载内核，
	// 否则要等下一次别的操作触发写入才生效，表现为"导入完没反应"。
	if mb, err := json.MarshalIndent(s.ProcessRules(), "", "  "); err == nil {
		if err := writeFileAtomic(filepath.Join(dataDir(), procRulesJSON), mb, 0o644); err != nil {
			return fmt.Errorf("配置已导入，但保存进程规则失败: %w", err)
		}
	}
	if mb, err := json.MarshalIndent(s.IgnoredProcesses(), "", "  "); err == nil {
		if err := writeFileAtomic(filepath.Join(dataDir(), procIgnoredJSON), mb, 0o644); err != nil {
			return fmt.Errorf("配置已导入，但保存忽略列表失败: %w", err)
		}
	}
	if err := s.writeProcRulesYAML(); err != nil {
		return fmt.Errorf("配置已导入，但写规则文件失败: %w", err)
	}

	if s.mgr != nil && s.mgr.IsRunning() {
		if err := s.RestartKernel(); err != nil {
			return fmt.Errorf("配置已导入，但重载内核失败: %w", err)
		}
	}
	return nil
}

// ---------- 节点延迟历史 ----------

// DelaySample 是一次测速结果。
type DelaySample struct {
	Time  int64 `json:"t"` // Unix 秒
	Delay int32 `json:"d"` // 延迟毫秒，<=0 表示超时/失败
}

// delayHistoryKeep 每个节点保留最近 100 次测速。
const delayHistoryKeep = 100

// NodeDelayHistory 返回所有节点的延迟历史，按时间升序。
func (s *CoreService) NodeDelayHistory() map[string][]DelaySample {
	s.delayMu.Lock()
	defer s.delayMu.Unlock()
	out := make(map[string][]DelaySample, len(s.delayHistory))
	for k, v := range s.delayHistory {
		cp := make([]DelaySample, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

// recordDelay 记录一次测速结果。容量到顶就丢最旧的。
func (s *CoreService) recordDelay(name string, delay int32) {
	s.delayMu.Lock()
	defer s.delayMu.Unlock()
	if s.delayHistory == nil {
		s.delayHistory = make(map[string][]DelaySample)
	}
	list := append(s.delayHistory[name], DelaySample{Time: time.Now().Unix(), Delay: delay})
	if len(list) > delayHistoryKeep {
		list = list[len(list)-delayHistoryKeep:]
	}
	s.delayHistory[name] = list
}

// ---------- 规则可视化 ----------

// RuleView 给前端展示的规则条目。
type RuleView struct {
	Type    string `json:"type"`
	Payload string `json:"payload"`
	Proxy   string `json:"proxy"`
}

// ListRules 返回当前生效的分流规则，顺序即匹配顺序。
func (s *CoreService) ListRules() ([]RuleView, error) {
	if s.api == nil {
		return nil, fmt.Errorf("内核未就绪")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rules, err := s.api.Rules(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]RuleView, 0, len(rules))
	for _, r := range rules {
		out = append(out, RuleView{Type: r.Type, Payload: r.Payload, Proxy: r.Proxy})
	}
	return out, nil
}

// startKernelWatchdog 内核异常退出后的自动恢复。
//
// 策略：10 分钟窗口内最多 5 次重启，等待时间按 2s/4s/8s… 指数退避并封顶
// 1 分钟；一次运行满 1 分钟后再崩，视为新故障重新计数。用户主动退出会
// 先 Stop 看门狗，绝不会触发自动重启。
func (s *CoreService) startKernelWatchdog() {
	s.mu.RLock()
	mgr := s.mgr
	s.mu.RUnlock()
	if mgr == nil {
		return
	}

	wd := kernel.NewWatchdog(kernel.WatchdogOptions{
		Config: kernel.WatchdogConfig{
			Window:      10 * time.Minute,
			MaxRestarts: 5,
			BaseDelay:   2 * time.Second,
			MaxDelay:    time.Minute,
			StableAfter: time.Minute,
		},
		Restart: func() error {
			if s.Quitting() {
				return fmt.Errorf("程序正在退出，取消自动重启")
			}
			return s.restartKernel(false)
		},
		OnRetry: func(attempt int, delay time.Duration, info kernel.ExitInfo) {
			// 第一次崩就悄悄拉起，不打扰用户；连续崩才提示。
			if attempt >= 2 && s.app != nil {
				s.app.Event.Emit(
					"kernel-crashed",
					fmt.Sprintf("内核反复退出（第 %d 次：%s），%s 后重试", attempt, info.Reason, delay),
				)
			}
		},
		OnExhausted: func(_ int, message string) {
			if s.Quitting() || s.IsShuttingDown() {
				return
			}
			// 内核已无法自动恢复，系统代理若还指向它会让整台机器断网。
			// WinINET 与 WinHTTP 都要还原；恢复走代理事务锁，
			// 与用户手动开关、Stop/Shutdown 串行，不会交错写注册表。
			// 失败时保留备份等下次启动重试。
			if err := s.restoreSystemProxy(); err != nil {
				s.dbg("watchdog exhausted: restore system proxy failed: %v", err)
			}
			if err := s.restoreWinHTTPIfPending(); err != nil {
				s.dbg("watchdog exhausted: restore WinHTTP failed: %v", err)
			}
			if s.app != nil {
				s.app.Event.Emit("kernel-crashed", message)
			}
		},
		Logf: func(format string, args ...any) { s.dbg(format, args...) },
	})

	s.mu.Lock()
	s.watchdog = wd
	s.mu.Unlock()

	mgr.OnExit = func(info kernel.ExitInfo) {
		s.dbg("kernel exited unexpectedly: code=%d uptime=%s reason=%s",
			info.ExitCode, info.Uptime, info.Reason)
		// 旧内核进程已退出，复用到它的空闲连接必须丢弃。
		if s.api != nil {
			s.api.CloseIdleConnections()
		}
		if s.Quitting() {
			return
		}
		wd.ReportExit(info)
	}
}

// resumeWatchdog 在用户手动启动/重启成功后恢复自动恢复并清空失败历史。
func (s *CoreService) resumeWatchdog() {
	s.mu.RLock()
	wd := s.watchdog
	s.mu.RUnlock()
	if wd != nil {
		wd.Resume()
	}
}

// pauseWatchdog 在用户手动停止内核后取消待执行的重启。
func (s *CoreService) pauseWatchdog() {
	s.mu.RLock()
	wd := s.watchdog
	s.mu.RUnlock()
	if wd != nil {
		wd.Pause()
	}
}

// probeTwice 对同一目标测两次：第一次失败隔 3 秒复测，两次都失败才算失败。
// 探测要求「5 秒内完成建连+TLS+HTTP」，节点繁忙时会偶发顶满超时，
// 而真实流量走长连接根本不受影响——实测约 20% 偶发 Timeout 却曾
// 连续两次撞线触发"网络不通"误报。复测一次过滤这种抖动。
func probeTwice(probe func() (int, error), retryDelay time.Duration) bool {
	if d, err := probe(); err == nil && d > 0 {
		return true
	}
	time.Sleep(retryDelay)
	d, err := probe()
	return err == nil && d > 0
}

// startNetworkHealthCheck 每 2 分钟测一次代理链路是否通。
// 连续 2 次失败才告警（避免瞬时波动误报）；告警只在恢复前发一次，
// 不再每 4 分钟重复弹窗。
func (s *CoreService) startNetworkHealthCheck() {
	failCount := 0
	alerted := false
	s.goSafe("网络健康检查", func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		// 首次检查等 30 秒，等内核完全就绪
		time.Sleep(30 * time.Second)
		for {
			select {
			case <-ticker.C:
			}
			if s.Quitting() {
				return
			}
			// 单轮异常只丢这一轮，定时器继续跑
			s.tickSafe("网络健康检查", func() { s.healthCheckOnce(&failCount, &alerted) })
		}
	})
}

// healthCheckOnce 跑一轮代理链路检测。
// 抽成方法是为了让每轮都能被 tickSafe 包住：检测涉及网络请求，
// 单轮偶发 panic 不该让"网络告警"这个功能永久停摆。
func (s *CoreService) healthCheckOnce(failCount *int, alerted *bool) {
	// 内核没在运行时检测没有意义，否则用户主动停掉内核后
	// 会一直收到"代理链路不通"的误报。
	if s.mgr == nil || !s.mgr.IsRunning() || s.api == nil {
		*failCount, *alerted = 0, false
		return
	}

	s.mu.RLock()
	mode := s.mode
	group := configgen.MainProxyGroup(s.subConfig)
	s.mu.RUnlock()

	// 直连模式没有代理链路可测；没有可用策略组时也不该断言代理不通。
	// 测主策略组而不是 GLOBAL：GLOBAL 默认指向 DIRECT，测它等于测直连，
	// 代理真的坏了也发现不了。
	if mode == "direct" || group == "" {
		*failCount, *alerted = 0, false
		return
	}

	ok := probeTwice(func() (int, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return s.api.Delay(ctx, group, "https://www.gstatic.com/generate_204", 5000)
	}, 3*time.Second)
	if !ok {
		*failCount++
		if *failCount >= 2 && !*alerted {
			*alerted = true
			if s.app != nil {
				s.app.Event.Emit("network-degraded", "代理链路连续 2 次检测失败，网络可能不通")
			}
		}
	} else {
		*failCount, *alerted = 0, false
	}
}

// ---------- 流量告警 ----------

// TrafficAlertLimit 日流量告警阈值（字节）。0 表示不告警。
func (s *CoreService) TrafficAlertLimit() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.alertLimit
}

// SetTrafficAlertLimit 设置日流量告警阈值（MB）。0 关闭告警。
func (s *CoreService) SetTrafficAlertLimit(mb int64) {
	if mb < 0 {
		mb = 0
	}
	s.mu.Lock()
	s.alertLimit = mb * 1024 * 1024
	s.mu.Unlock()
}

// checkTrafficAlertToday 检查今日累计流量是否超阈值。
//
// "当日只告警一次"按日期判断，而不是一个进程级的布尔值——否则程序
// 连开几天也只在第一天提醒一次。状态收进 CoreService 并加锁，
// 避免采样 goroutine 与设置调用并发读写。
func (s *CoreService) checkTrafficAlertToday() {
	limit := s.TrafficAlertLimit()
	if limit <= 0 || s.app == nil {
		return
	}

	now := time.Now()
	today := now.Format("2006-01-02")

	s.mu.RLock()
	already := s.alertSentDay == today
	s.mu.RUnlock()
	if already {
		return
	}

	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	s.histMu.Lock()
	var up, down int64
	for _, sample := range s.history {
		if sample.Time >= todayStart {
			up += sample.Up
			down += sample.Down
		}
	}
	s.histMu.Unlock()

	total := up + down
	if total < limit {
		return
	}

	// 再检查一次并置位，防止并发重复弹窗
	s.mu.Lock()
	if s.alertSentDay == today {
		s.mu.Unlock()
		return
	}
	s.alertSentDay = today
	s.mu.Unlock()

	s.app.Event.Emit("traffic-alert", fmt.Sprintf("今日流量已达 %s，超过设定阈值", formatBytes(total)))
}

// formatBytes 字节转人类可读。
func formatBytes(n int64) string {
	f := float64(n)
	switch {
	case f >= 1<<30:
		return fmt.Sprintf("%.2f GB", f/(1<<30))
	case f >= 1<<20:
		return fmt.Sprintf("%.1f MB", f/(1<<20))
	case f >= 1<<10:
		return fmt.Sprintf("%.0f KB", f/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// ---------- 日志导出 ----------

// ExportLogs 返回当前日志内容（纯文本，每行一条）。
func (s *CoreService) ExportLogs() string {
	if s.mgr == nil {
		return ""
	}
	return s.mgr.Logs.Dump()
}

// ---------- 节点收藏 ----------

// HomeLocation 返回地图上"本机"的位置。
type HomeLocation struct {
	Lon   float64 `json:"lon"`
	Lat   float64 `json:"lat"`
	Label string  `json:"label"`
}

// HomeLocation 读取当前设置的本机坐标。
func (s *CoreService) HomeLocation() HomeLocation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	label := s.homeLabel
	if label == "" {
		label = "本机"
	}
	return HomeLocation{Lon: s.homeLon, Lat: s.homeLat, Label: label}
}

// SetHomeLocation 设置本机坐标。地图的起点和连线都以它为基准。
func (s *CoreService) SetHomeLocation(lon, lat float64, label string) error {
	if lon < -180 || lon > 180 {
		return fmt.Errorf("经度必须在 -180 ~ 180 之间")
	}
	if lat < -90 || lat > 90 {
		return fmt.Errorf("纬度必须在 -90 ~ 90 之间")
	}
	if strings.TrimSpace(label) == "" {
		label = "本机"
	}
	s.mu.Lock()
	s.homeLon, s.homeLat, s.homeLabel = lon, lat, label
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// FavoriteNodes 返回收藏的节点名列表。
func (s *CoreService) FavoriteNodes() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.favorites))
	for name, v := range s.favorites {
		if v {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// IsFavorite 判断节点是否已收藏。
func (s *CoreService) IsFavorite(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.favorites[name]
}

// ToggleFavorite 切换收藏状态，返回切换后的状态。
func (s *CoreService) ToggleFavorite(name string) bool {
	s.mu.Lock()
	if s.favorites == nil {
		s.favorites = make(map[string]bool)
	}
	s.favorites[name] = !s.favorites[name]
	on := s.favorites[name]
	if !on {
		delete(s.favorites, name)
	}
	s.mu.Unlock()
	s.saveAppState()
	return on
}

// ---------- 托盘快捷操作 ----------

// Mode 返回当前代理模式。
func (s *CoreService) Mode() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mode
}

// pickSelectorGroup 确定性地挑一个用户策略组。
//
// map 迭代顺序是随机的，"取第一个 Selector" 在多策略组订阅里会每次
// 选到不同的组，表现为托盘菜单偶尔选错节点。规则改为：
// 成员多的优先（通常是主选择组），成员数相同再按名字排序。
// mustContain 非空时只考虑包含该节点的组。
func pickSelectorGroup(proxies map[string]kernel.Proxy, mustContain string) string {
	names := make([]string, 0, len(proxies))
	for name, p := range proxies {
		if p.Type != "Selector" || builtinGroupNames[name] ||
			strings.HasPrefix(name, configgen.ProcessGroupPrefix) {
			continue
		}
		if mustContain != "" {
			ok := false
			for _, m := range p.All {
				if m == mustContain {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return ""
	}
	sort.Slice(names, func(i, j int) bool {
		li, lj := len(proxies[names[i]].All), len(proxies[names[j]].All)
		if li != lj {
			return li > lj
		}
		return names[i] < names[j]
	})
	return names[0]
}

// QuickNodes 返回 topN 个延迟最低的节点名和当前选中节点。
// 托盘菜单打开时调用，要快，只走已缓存的测速数据。
func (s *CoreService) QuickNodes(topN int) ([]string, string) {
	if s.api == nil {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	proxies, _, err := s.allProxies(ctx)
	if err != nil {
		return nil, ""
	}

	active := ""
	if group := pickSelectorGroup(proxies, ""); group != "" {
		active = proxies[group].Now
	}

	type nodeInfo struct {
		name  string
		delay int
	}
	var nodes []nodeInfo
	for name, p := range proxies {
		if builtinGroupNames[name] {
			continue
		}
		switch p.Type {
		case "Selector", "URLTest", "Fallback", "LoadBalance":
			continue
		}
		d := 99999
		s.delayMu.Lock()
		if hist := s.delayHistory[name]; len(hist) > 0 {
			last := hist[len(hist)-1]
			if last.Delay > 0 {
				d = int(last.Delay)
			}
		}
		s.delayMu.Unlock()
		nodes = append(nodes, nodeInfo{name, d})
	}
	sort.Slice(nodes, func(i, j int) bool {
		fi := s.IsFavorite(nodes[i].name)
		fj := s.IsFavorite(nodes[j].name)
		if fi != fj {
			return fi // 收藏的排前面
		}
		return nodes[i].delay < nodes[j].delay
	})
	if len(nodes) > topN {
		nodes = nodes[:topN]
	}
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.name
	}
	return names, active
}

// QuickSelectNode 快速切换当前出口节点。
func (s *CoreService) QuickSelectNode(name string) error {
	if s.api == nil {
		return fmt.Errorf("内核未就绪")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	proxies, err := s.api.Proxies(ctx)
	if err != nil {
		return err
	}
	// 优先选包含该节点的策略组，没有则退回主选择组
	group := pickSelectorGroup(proxies, name)
	if group == "" {
		group = pickSelectorGroup(proxies, "")
	}
	if group == "" {
		return fmt.Errorf("找不到策略组")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	return s.api.Select(ctx2, group, name)
}

// ---------- 内核版本更新 ----------

// CheckCoreUpdate 查询 mihomo 的最新 release，和当前内核版本对比。
// 版本号从内核的外部控制 API 读，读不到就返回空（前端显示"未知"）。
func (s *CoreService) CheckCoreUpdate() (*kernel.LatestInfo, error) {
	cur := ""
	// Boot 早期失败时 s.api 可能尚未初始化，此处必须判空，
	// 否则设置页一点"检查更新"就会空指针崩溃。
	if s.api != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if v, err := s.api.Version(ctx); err == nil {
			cur = v.Version
		}
		cancel()
	}
	// 国内访问 GitHub 可能很慢，给 25 秒
	return kernel.CheckUpdate(cur, 25*time.Second)
}

// UpdateCore 下载新内核并替换，随后重启内核让新版本生效。
// 返回新内核的 sha256 前 12 位。
//
// url 参数只用于比对：真正下载的地址由后端重新向 GitHub 查询后决定。
// 否则前端（或任何能调用本方法的东西）传一个任意 URL 就能让我们
// 下载并执行任意程序——TUN 场景下还是管理员权限。
// bgReport 是后台任务的 panic 出口：落日志 + 通知界面。
//
// 不能只记日志——用户看不到日志文件，只会发现"某个功能不动了"。
func (s *CoreService) bgReport(name string, err any, stack []byte) {
	s.dbg("后台任务 %s panic: %v\n%s", name, err, stack)
	if s.app != nil {
		s.app.Event.Emit("background-error", safego.Describe(name, err))
	}
}

// goSafe 起一个 panic 不会带走进程的后台任务（一次性任务用）。
func (s *CoreService) goSafe(name string, fn func()) {
	safego.Go(name, fn, s.bgReport)
}

// tickSafe 包住周期任务的单轮逻辑。某一轮 panic 只丢这一轮，
// 定时器在外层继续跑——否则一次偶发异常就让功能永久停摆。
func (s *CoreService) tickSafe(name string, fn func()) {
	safego.Run(name, fn, s.bgReport)
}

// coreDownloadTimeout 是整个下载阶段的总预算（多个源共享）。
//
// 实测：22MB 的包走镜像约 6.2 分钟（≈60KB/s），官方直链在国内 0 字节。
// 原先给 3 分钟，必然每一次都超时——这正是"一直卡在更新中"的原因。
// 给 12 分钟留出网络波动余量；进度条会实时告诉用户还在动。
const coreDownloadTimeout = 12 * time.Minute

func (s *CoreService) UpdateCore(url string) (string, error) {
	if s.mgr == nil {
		return "", fmt.Errorf("内核管理器未初始化")
	}

	info, err := kernel.CheckUpdate(s.Status().Version, 30*time.Second)
	if err != nil {
		return "", fmt.Errorf("无法确认最新内核版本，已取消升级: %w", err)
	}
	// 已经是最新版就没必要停内核、断掉全部连接再换一个相同的文件。
	// Current 为空说明内核没在运行、读不到版本，此时不拦，交给用户决定。
	if info.Current != "" && !info.HasUpdate {
		return "", fmt.Errorf("当前已是最新内核版本 %s", info.Latest)
	}
	if url != "" && url != info.URL {
		return "", fmt.Errorf("下载地址与官方发布不一致，已拒绝")
	}
	// 没有摘要或大小信息时不升级：只靠 HTTPS 无法证明二进制就是官方产物。
	if strings.TrimSpace(info.Digest) == "" || info.Size <= 0 {
		return "", fmt.Errorf("官方 release 缺少 sha256 摘要或大小信息，已拒绝自动升级")
	}

	beforeVersion := s.Status().Version

	// 先把包下完再停内核。
	// 下载要几分钟，原来的顺序是"先停内核再下载"，用户在这几分钟里完全断网，
	// 而且下载超时失败后还得再等一次重启——观感就是"一直卡在更新中"。
	var lastEmit time.Time
	onProgress := func(done, total int64) {
		if s.app == nil {
			return
		}
		// 节流到约 4 次/秒；最后一个字节必须推，否则进度停在 99%
		if total > 0 && done < total && time.Since(lastEmit) < 250*time.Millisecond {
			return
		}
		lastEmit = time.Now()
		var text string
		if total > 0 {
			pct := done * 100 / total
			if pct > 100 {
				pct = 100
			}
			text = fmt.Sprintf("%d%%", pct)
		} else {
			text = fmt.Sprintf("%.1f MB", float64(done)/(1<<20))
		}
		s.app.Event.Emit("core-update-progress", text)
	}

	exe, err := s.mgr.DownloadCore(info.URL, info.Digest, info.Size, coreDownloadTimeout, onProgress)
	if err != nil {
		// 此时内核还在跑，用户不受影响，直接报错即可
		return "", err
	}

	// exe 被占用时替换会失败，下完包才停内核
	if err := s.StopKernel(); err != nil {
		return "", fmt.Errorf("停止内核失败: %w", err)
	}

	res, err := s.mgr.InstallCore(exe)
	if err != nil {
		// 替换失败要把服务拉回来，不能让用户断网
		_ = s.RestartKernel()
		return "", err
	}

	rec := kernel.UpgradeRecord{
		BeforeVersion: beforeVersion,
		TargetVersion: info.Latest,
		Hash:          res.Hash,
		BackupPath:    res.BackupPath,
		ReplacedAt:    time.Now().Format(time.RFC3339),
	}

	if err := s.RestartKernel(); err != nil {
		// 新内核启动失败：恢复旧版本并重新拉起，保证用户不至于断网。
		rec.RolledBack = true
		rec.RollbackReason = err.Error()
		rec.RolledBackAt = time.Now().Format(time.RFC3339)
		rollbackErr := s.mgr.RollbackBinary()
		var restartErr error
		if rollbackErr == nil {
			restartErr = s.RestartKernel()
		}
		if saveErr := s.mgr.SaveUpgradeRecord(rec); saveErr != nil {
			s.dbg("save upgrade record failed: %v", saveErr)
		}
		s.dbg("core upgrade rolled back: %s -> %s, reason=%v, rollback=%v, restartOld=%v",
			beforeVersion, info.Latest, err, rollbackErr, restartErr)

		if rollbackErr != nil {
			return res.Hash, fmt.Errorf("新内核启动失败，且回滚旧内核失败: %v（回滚错误: %w）", err, rollbackErr)
		}
		if restartErr != nil {
			return res.Hash, fmt.Errorf("新内核启动失败，已回滚但旧内核仍无法启动: %v（旧内核错误: %w）", err, restartErr)
		}
		return res.Hash, fmt.Errorf("新内核启动失败，已回滚到 %s: %w", beforeVersion, err)
	}

	if err := s.mgr.SaveUpgradeRecord(rec); err != nil {
		s.dbg("save upgrade record failed: %v", err)
	}
	s.dbg("core upgraded: %s -> %s hash=%s backup=%s",
		beforeVersion, info.Latest, res.Hash, res.BackupPath)
	return res.Hash, nil
}

// ResetCore 回退到内置内核：清除升级标记、删掉磁盘上的内核文件。
func (s *CoreService) ResetCore() error {
	if s.mgr == nil {
		return fmt.Errorf("内核管理器未初始化")
	}
	_ = s.StopKernel()
	kernel.ClearCustomMark(s.mgr.DataDir())
	_ = os.Remove(filepath.Join(s.mgr.DataDir(), "bin", "mihomo.exe"))
	// 文件删掉了必须重新释放内置内核：EnsureBinary 只在启动时调用，
	// 这里不补一步，RestartKernel 会因为没有可执行文件而失败，
	// 用户点了"回退内置"反而彻底断网。
	if _, err := s.mgr.EnsureBinary(embeddedKernel); err != nil {
		return fmt.Errorf("恢复内置内核失败: %w", err)
	}
	return s.RestartKernel()
}

// CoreCustomized 磁盘上的内核是否已被手动升级（而非内置版本）。
func (s *CoreService) CoreCustomized() bool {
	if s.mgr == nil {
		return false
	}
	return kernel.IsCustomCore(s.mgr.DataDir())
}

// ---------- 开机自启 ----------

func (s *CoreService) AutoStart() bool {
	return autostart.Enabled()
}

func (s *CoreService) SetAutoStart(on bool) error {
	if err := autostart.Set(on, s.admin()); err != nil {
		return fmt.Errorf("设置开机自启失败: %w", err)
	}
	return nil
}

// IsAdmin 让界面知道当前有没有管理员权限。
func (s *CoreService) IsAdmin() bool {
	return s.admin()
}

// RelaunchElevated 以管理员身份重启自己。成功后当前进程退出。
func (s *CoreService) RelaunchElevated() error {
	if elevate.IsElevated() {
		return fmt.Errorf("已经是管理员权限")
	}
	if err := elevate.RelaunchAsAdmin(); err != nil {
		return err
	}
	// 先停内核、还原系统代理，再退出，把单实例锁让给新进程。
	s.Shutdown()
	s.goSafe("退出进程", func() {
		time.Sleep(400 * time.Millisecond)
		os.Exit(0)
	})
	return nil
}

// ---------- 连接 ----------

// connCacheTTL 是连接表缓存窗口。前端每轮会同时请求 Traffic 和 Connections，
// 两个接口各拉一次整表；500ms 内复用同一份响应，既省内核处理也省 IPC 序列化。
const connCacheTTL = 500 * time.Millisecond

// connections 返回连接表，带短缓存与并发合并。
// 锁覆盖整个请求过程：并发进来的第二个调用会等第一个完成，然后直接命中缓存。
func (s *CoreService) connections(ctx context.Context) (*kernel.ConnectionsResp, error) {
	if s.api == nil {
		return nil, fmt.Errorf("内核未就绪")
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.connCache != nil && time.Since(s.connCacheAt) < connCacheTTL {
		return s.connCache, nil
	}
	resp, err := s.api.Connections(ctx)
	if err != nil {
		return nil, err
	}
	s.connCache = resp
	s.connCacheAt = time.Now()
	return resp, nil
}

func (s *CoreService) invalidateConnCache() {
	s.connMu.Lock()
	s.connCache = nil
	s.connCacheAt = time.Time{}
	s.connMu.Unlock()
}

func (s *CoreService) Connections() ([]ConnView, error) {
	out := []ConnView{}
	if s.api == nil {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	resp, err := s.connections(ctx)
	if err != nil {
		return out, err
	}
	for _, c := range resp.Connections {
		host := c.Metadata.Host
		if host == "" {
			host = c.Metadata.DestinationIP
		}
		proc := c.Metadata.Process
		ident := s.identifyConnection(proc, c.Metadata.ProcessPath)
		if proc == "" {
			if ident.Name != "" {
				proc = ident.Name
			} else {
				proc = "—"
			}
		}
		processPath := c.Metadata.ProcessPath
		if processPath == "" && ident.Kind == procid.KindPath {
			processPath = ident.Path
		}
		dest := c.Metadata.DestinationIP
		if c.Metadata.DestinationPort != "" {
			dest = net.JoinHostPort(c.Metadata.DestinationIP, c.Metadata.DestinationPort)
		}
		out = append(out, ConnView{
			ID:          c.ID,
			Host:        host,
			Dest:        dest,
			DestIP:      c.Metadata.DestinationIP,
			Process:     proc,
			ProcessPath: processPath,
			ProcessKey:  ident.Key,
			Chains:      strings.Join(c.Chains, " → "),
			Rule:        c.Rule,
			Upload:      c.Upload,
			Download:    c.Download,
			Start:       c.Start,
			Network:     c.Metadata.Network,
		})
	}
	return out, nil
}

// identifyConnection 把 mihomo 上报的进程信息转换为稳定身份。
//
// mihomo 通常能给出完整 processPath；权限不足的进程只有名字。
// 此时用进程快照补齐路径：只有同名进程唯一时才可安全采用，
// 多实例（如同名的两个 chrome.exe）必须降级为名称规则并记录日志。
func (s *CoreService) identifyConnection(name, path string) procid.Identity {
	ident := procid.FromProcess(name, path)
	if path != "" || name == "" {
		if ident.Kind == procid.KindName && ident.Degraded {
			s.logIdentityFallback(ident.Key, ident.DegradeReason)
		}
		return ident
	}

	if s.procTracker != nil {
		switch res := s.procTracker.LookupName(name); res.State {
		case procid.LookupUnique:
			if res.Info.Path != "" {
				if full := procid.FromProcess(name, res.Info.Path); full.Kind == procid.KindPath {
					return full
				}
			}
			s.logIdentityFallback(ident.Key, "找到进程但完整路径无法用于规则匹配")
		case procid.LookupAmbiguous:
			s.logIdentityFallback(ident.Key,
				fmt.Sprintf("同名进程有 %d 个，无法确定完整路径", res.Candidates))
		default:
			s.logIdentityFallback(ident.Key, "无法从进程快照获取完整路径")
		}
	}
	return ident
}

// logIdentityFallback 对同一个身份做 10 分钟限频，避免 1.2 秒一次的
// 连接轮询把 debug.log 刷爆。
func (s *CoreService) logIdentityFallback(key, reason string) {
	if key == "" {
		return
	}
	now := time.Now()
	s.idLogMu.Lock()
	if s.idLogAt == nil {
		s.idLogAt = map[string]time.Time{}
	}
	if last, ok := s.idLogAt[key]; ok && now.Sub(last) < 10*time.Minute {
		s.idLogMu.Unlock()
		return
	}
	s.idLogAt[key] = now
	s.idLogMu.Unlock()
	s.dbg("process identity degraded: key=%s reason=%s", key, reason)
}

func (s *CoreService) CloseConnection(id string) error {
	if s.api == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := s.api.CloseConnection(ctx, id)
	s.invalidateConnCache()
	return err
}

// CloseAllConnections 断开全部活动连接。
// 改完进程策略后想让老连接立刻套用新规则时，这是唯一的手段——
// mihomo 只在建连时匹配规则，已经建立的连接不会自动改道。
func (s *CoreService) CloseAllConnections() error {
	if s.api == nil {
		return fmt.Errorf("内核未就绪")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.api.CloseAllConnections(ctx)
	s.invalidateConnCache()
	return err
}

// ---------- 流量 ----------

// Traffic 返回累计流量与瞬时速率。速率由两次采样差分得出。
func (s *CoreService) Traffic() TrafficView {
	out := TrafficView{}
	if s.api == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := s.connections(ctx)
	if err != nil {
		return out
	}
	now := time.Now()
	s.trafficMu.Lock()
	if !s.lastTick.IsZero() {
		dt := now.Sub(s.lastTick).Seconds()
		if dt > 0.2 {
			s.rateUp = int64(float64(resp.UploadTotal-s.lastUp) / dt)
			s.rateDown = int64(float64(resp.DownloadTotal-s.lastDown) / dt)
			if s.rateUp < 0 {
				s.rateUp = 0
			}
			if s.rateDown < 0 {
				s.rateDown = 0
			}
		}
	}
	s.lastUp = resp.UploadTotal
	s.lastDown = resp.DownloadTotal
	s.lastTick = now
	up, down := s.rateUp, s.rateDown
	s.trafficMu.Unlock()

	out.UpTotal = resp.UploadTotal
	out.DownTotal = resp.DownloadTotal
	out.UpRate = up
	out.DownRate = down
	return out
}

// ---------- 流量历史 ----------

// TrafficSample 是一分钟的流量样本。
type TrafficSample struct {
	Time int64 `json:"t"` // 该分钟起点的 Unix 秒
	Up   int64 `json:"u"` // 上行字节
	Down int64 `json:"d"` // 下行字节
}

// historyKeep 最多保留 7 天的分钟样本：7*24*60 = 10080 条。
const historyKeep = 7 * 24 * 60

// TrafficHistory 返回最近的分钟级流量样本，按时间升序。
func (s *CoreService) TrafficHistory() []TrafficSample {
	s.histMu.Lock()
	defer s.histMu.Unlock()
	out := make([]TrafficSample, len(s.history))
	copy(out, s.history)
	return out
}

// historyPath 流量历史的落盘路径。
func (s *CoreService) historyPath() string {
	return filepath.Join(dataDir(), "traffic-history.json")
}

// loadHistory 启动时读历史。
func (s *CoreService) loadHistory() {
	data, err := os.ReadFile(s.historyPath())
	if err != nil {
		return
	}
	var list []TrafficSample
	if err := json.Unmarshal(data, &list); err != nil {
		return
	}
	s.histMu.Lock()
	s.history = list
	s.histMu.Unlock()
}

// saveHistory 落盘。数据量不大（最多 1 万条），直接整体写。
func (s *CoreService) saveHistory() {
	s.histMu.Lock()
	data, err := json.Marshal(s.history)
	s.histMu.Unlock()
	if err != nil {
		return
	}
	_ = writeFileAtomic(s.historyPath(), data, 0o644)
}

// appendSample 追加一条样本，并裁剪到保留窗口内。
func (s *CoreService) appendSample(sample TrafficSample) {
	s.histMu.Lock()
	s.history = append(s.history, sample)
	if len(s.history) > historyKeep {
		s.history = s.history[len(s.history)-historyKeep:]
	}
	s.histMu.Unlock()
}

// startHistorySampler 每分钟从 mihomo 读累计流量，差分出这一分钟的实际用量。
// 用累计值而不是瞬时速率累加，更准、也更省资源。
func (s *CoreService) startHistorySampler() {
	s.loadHistory()

	var lastUp, lastDown int64
	var lastMin int64

	s.goSafe("流量采样", func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			if s.Quitting() {
				return
			}
			// 单轮异常只丢这一轮，下一分钟照常采样
			s.tickSafe("流量采样", func() { s.sampleTrafficOnce(&lastUp, &lastDown, &lastMin) })
		}
	})
}

// sampleTrafficOnce 采一次样并落盘。
// 抽成方法是为了让单轮能被 tickSafe 包住：采样要解析内核返回的 JSON，
// 一轮异常不该让流量曲线永久停止更新（用户会以为统计坏了）。
func (s *CoreService) sampleTrafficOnce(lastUp, lastDown, lastMin *int64) {
	if s.api == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	resp, err := s.api.Connections(ctx)
	cancel()
	if err != nil {
		return
	}

	now := time.Now()
	min := now.Truncate(time.Minute).Unix()

	// 第一次只记基线，不出样本
	if *lastMin == 0 {
		*lastUp, *lastDown, *lastMin = resp.UploadTotal, resp.DownloadTotal, min
		return
	}

	up := resp.UploadTotal - *lastUp
	down := resp.DownloadTotal - *lastDown
	// mihomo 重启会把累计值清零，差值变负 —— 记 0 重新开始
	if up < 0 {
		up = 0
	}
	if down < 0 {
		down = 0
	}

	// 如果中间空了几分钟（比如睡眠），补空样本，避免曲线断层
	for t := *lastMin + 60; t < min; t += 60 {
		s.appendSample(TrafficSample{Time: t, Up: 0, Down: 0})
	}

	s.appendSample(TrafficSample{Time: min, Up: up, Down: down})
	*lastUp, *lastDown, *lastMin = resp.UploadTotal, resp.DownloadTotal, min

	// 检查当日流量告警（用今日累计值）
	s.checkTrafficAlertToday()

	s.saveHistory()
}

// ---------- 模式与日志 ----------

func (s *CoreService) SetMode(mode string) error {
	if s.api == nil {
		return fmt.Errorf("内核未就绪")
	}
	switch mode {
	case "rule", "global", "direct":
	default:
		return fmt.Errorf("不支持的模式: %s", mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 切到全局模式前检查 GLOBAL 组的出口。
	//
	// GLOBAL 是 mihomo 内置组，默认指向 DIRECT——直接切过去等于全机断网，
	// 用户看到的就是"点了没反应"（其实是网没了）。
	// 但只在它还是 DIRECT 时才兜底：用户自己选过出口就尊重他的选择，
	// 这也是 Clash Verge 的处理方式（他们把 GLOBAL 组置顶让用户自己挑）。
	if mode == "global" {
		if px, err := s.api.Proxies(ctx); err == nil {
			if g, ok := px["GLOBAL"]; ok && strings.EqualFold(g.Now, "DIRECT") {
				s.mu.RLock()
				group := configgen.MainProxyGroup(s.subConfig)
				s.mu.RUnlock()
				if group != "" {
					_ = s.api.Select(ctx, "GLOBAL", group)
				}
			}
		}
	}

	if err := s.api.SetMode(ctx, mode); err != nil {
		return err
	}

	s.mu.Lock()
	s.mode = mode
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

func (s *CoreService) Logs() []string {
	if s.mgr == nil {
		return []string{}
	}
	return s.mgr.Logs.Snapshot()
}

// LogDelta 是增量日志的一次返回：新增行 + 最新序号 + 是否截断。
type LogDelta struct {
	Lines []string `json:"lines"`
	Seq   uint64   `json:"seq"`
	// Truncated 为 true 表示游标之后的部分已经被滚出缓冲区，
	// 本次返回的是当前全部残留，前端可据此提示"更早日志已丢弃"。
	Truncated bool `json:"truncated"`
}

// LogsSince 增量拉取日志。since 传 0 表示首次全量。
// 前端下一轮把上次的 Seq 带回来即可，避免每轮重复传整个缓冲。
func (s *CoreService) LogsSince(since uint64) LogDelta {
	if s.mgr == nil {
		return LogDelta{Lines: []string{}}
	}
	lines, seq, truncated := s.mgr.Logs.Since(since)
	return LogDelta{Lines: lines, Seq: seq, Truncated: truncated}
}

func (s *CoreService) ClearLogs() {
	if s.mgr != nil {
		s.mgr.Logs.Clear()
	}
}

// OpenDataDir 在资源管理器里打开数据目录，方便看配置文件。
func (s *CoreService) OpenDataDir() error {
	dir := dataDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return exec.Command("explorer", dir).Start()
}

// ---------- 订阅 ----------

const (
	subConfigFile = "subscription.yaml"
	subMetaFile   = "subscription.json"
	subsFile      = "subs.json" // 多订阅列表
	appStateFile  = "app-state.json"
)

// appState 是用户上次退出时的运行状态，重启后自动恢复。
//
// 注意 TUN 的特殊性：开启它需要管理员权限，所以保存了 true
// 但这次是普通权限启动的，就只能保持关闭、提示用户以管理员重启。
type appState struct {
	TUN       bool            `json:"tun"`
	ProxyOn   bool            `json:"proxyOn"`
	Mode      string          `json:"mode"`
	WinX      int             `json:"winX"`
	WinY      int             `json:"winY"`
	WinW      int             `json:"winW"`
	WinH      int             `json:"winH"`
	Favorites map[string]bool `json:"favorites"`

	// TunPrevProxyOn 表示开 TUN 时临时关闭了由本程序接管的系统代理。
	// 关 TUN 后据此恢复，避免切换模式导致系统代理状态丢失。
	TunPrevProxyOn bool `json:"tunPrevProxyOn,omitempty"`

	// TunPrevRegistry 是开 TUN 前用户自己的系统代理设置（含外部代理软件）。
	// TUN 期间持久保存，关 TUN 后原样恢复，避免外部代理设置被静默丢失。
	TunPrevRegistry *proxyBackup `json:"tunPrevRegistry,omitempty"`
	// TunAfterDisable 是 TUN 生效后注册表的样貌，用于判定关 TUN 前
	// 是否被外部程序改过代理。
	TunAfterDisable *proxyBackup `json:"tunAfterDisable,omitempty"`
	// TunProxyPending 表示 TUN 已关闭但原始代理尚未恢复成功，需下次启动重试。
	TunProxyPending bool `json:"tunProxyPending,omitempty"`
	// TunRestoreTxn 记录恢复的字段级进度，用于重试时区分程序写入与用户新设置。
	TunRestoreTxn *tunRestoreState `json:"tunRestoreTxn,omitempty"`

	// WinHTTP 接管备份。数据是注册表二进制值（base64 存储），
	// Pending=true 表示设置仍处于被接管状态，需要在管理员进程里还原。
	WinHTTPBackup  []byte `json:"winHttpBackup,omitempty"`
	WinHTTPPending bool   `json:"winHttpPending,omitempty"`

	// 国内外智能分流开关。
	SmartRouting bool `json:"smartRouting,omitempty"`

	// Selections 记录用户在每个策略组里手动选中的节点（组名 → 节点名）。
	// mihomo 的选择器只存在内存里，内核一重启就回到默认项——
	// "开机自启后节点变了"就是这么来的，必须由我们落盘再写回。
	Selections map[string]string `json:"selections,omitempty"`

	// 首次启动向导进度。旧文件没有这些字段，零值即"从未开始"，
	// 由 GetWizardInfo 按"有订阅即视为已完成"做迁移。
	WizardPhase  string `json:"wizardPhase,omitempty"`
	WizardStep   string `json:"wizardStep,omitempty"`
	WizardMode   string `json:"wizardMode,omitempty"`
	WizardNet    string `json:"wizardNetwork,omitempty"`
	WizardDoneAt int64  `json:"wizardDoneAt,omitempty"`

	// 地图本机位置（不填则用默认值）
	HomeLon   *float64 `json:"homeLon,omitempty"`
	HomeLat   *float64 `json:"homeLat,omitempty"`
	HomeLabel string   `json:"homeLabel,omitempty"`

	// Version 用于识别未来版本写下的配置。旧文件没有该字段，按 0 处理。
	Version int `json:"version,omitempty"`
}

type subMeta struct {
	URL       string `json:"url"`
	Name      string `json:"name"`
	FetchedAt int64  `json:"fetchedAt"`
	Insecure  bool   `json:"insecure"`
	Upload    int64  `json:"upload"`
	Download  int64  `json:"download"`
	Total     int64  `json:"total"`
	Expire    int64  `json:"expire"`
	WebPage   string `json:"webPage"`
	UpdateHrs int    `json:"updateHrs"`
}

// ---------- 多订阅 ----------

// subsStore 是订阅列表的磁盘格式。
type subsStore struct {
	Items  []subMeta `json:"items"`
	Active int       `json:"active"`
	// Version 同 appState：用于识别未来版本，旧文件按 0 处理。
	Version int `json:"version,omitempty"`
}

// subFileName 为每个订阅的原始配置起个稳定文件名。
// 命名规则统一放在 subscription 包里，base64 订阅的 file provider
// 会用同一个文件名定位原文。
func subFileName(rawURL string) string {
	return subscription.RawFileName(rawURL)
}

// writeSubscriptionFiles 落盘订阅原文，以及 base64 订阅给内核 provider
// 准备的解码后节点列表。两者成对写入，避免内核启动时 provider 文件缺失。
func (s *CoreService) writeSubscriptionFiles(url string, res *subscription.Result) error {
	dir := dataDir()
	if err := writeFileAtomic(filepath.Join(dir, subFileName(url)), res.Raw, 0o600); err != nil {
		return fmt.Errorf("保存订阅配置失败: %w", err)
	}

	providerPath := filepath.Join(dir, subscription.ProviderFileName(url))
	if len(res.ProviderContent) > 0 {
		if err := writeFileAtomic(providerPath, res.ProviderContent, 0o600); err != nil {
			return fmt.Errorf("保存订阅节点列表失败: %w", err)
		}
	} else {
		// 订阅从 base64 变成 Clash 时，清掉遗留的 provider 文件。
		_ = os.Remove(providerPath)
	}
	return nil
}

func (s *CoreService) loadSubs() {
	path := filepath.Join(dataDir(), subsFile)
	var st subsStore
	state, err := readConfigJSON(path, &st)
	switch state {
	case configMissing:
		// 没有多订阅文件：看有没有旧的单订阅文件，有就迁移成列表的第 0 个。
		s.migrateSingleSub()
		return
	case configOK:
	default:
		// 损坏/空文件必须保留原文件并提示，不能当作空订阅继续，
		// 否则下一次 saveSubs 会把用户全部订阅覆盖掉。
		s.reportConfigProblem(path, state, err)
		return
	}
	if configVersionUnsupported(st.Version) {
		s.reportConfigProblem(path, configUnsupported, nil)
		return
	}
	if len(st.Items) == 0 {
		return
	}
	if st.Active < 0 || st.Active >= len(st.Items) {
		st.Active = 0
	}
	s.mu.Lock()
	s.subs = st.Items
	s.activeIdx = st.Active
	s.mu.Unlock()
}

// migrateSingleSub 把旧版的单订阅文件搬到新的多订阅列表里，
// 让升级后不用重新填一遍地址。
func (s *CoreService) migrateSingleSub() {
	dir := dataDir()
	path := filepath.Join(dir, subMetaFile)
	var m subMeta
	state, err := readConfigJSON(path, &m)
	if state == configMissing {
		return
	}
	if state != configOK {
		s.reportConfigProblem(path, state, err)
		return
	}
	if m.URL == "" {
		return
	}
	// 把当前那份原始配置搬到 per-subscription 文件。
	if cb, err := os.ReadFile(filepath.Join(dir, subConfigFile)); err == nil {
		_ = writeFileAtomic(filepath.Join(dir, subFileName(m.URL)), cb, 0o600)
	}
	s.mu.Lock()
	s.subs = []subMeta{m}
	s.activeIdx = 0
	s.mu.Unlock()
	s.saveSubs()
}

func (s *CoreService) saveSubs() {
	s.mu.RLock()
	// 必须在锁内拷贝：直接传 s.subs 会让 Marshal 在锁外遍历共享底层数组，
	// 与写锁下的原地修改（SetSubInsecure/removeSubscription 等）构成数据竞争。
	items := append([]subMeta(nil), s.subs...)
	st := subsStore{Items: items, Active: s.activeIdx, Version: currentConfigVersion}
	s.mu.RUnlock()
	if mb, err := json.MarshalIndent(st, "", "  "); err == nil {
		if err := writeFileAtomic(filepath.Join(dataDir(), subsFile), mb, 0o600); err != nil {
			s.dbg("save subscriptions failed: %v", err)
		}
	}
}

// ListSubscriptions 返回所有订阅及当前激活的是哪个。
func (s *CoreService) ListSubscriptions() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]map[string]any, 0, len(s.subs))
	for _, m := range s.subs {
		out = append(out, map[string]any{
			"url":       m.URL,
			"name":      m.Name,
			"fetchedAt": m.FetchedAt,
			"upload":    m.Upload,
			"download":  m.Download,
			"total":     m.Total,
			"expire":    m.Expire,
			// 缺这个字段前端就永远看不到"恢复证书校验"按钮，
			// 一旦点过忽略证书就无法再关掉——安全设置单项锁死。
			"insecure": m.Insecure,
			"active":   m.URL == s.subURL,
		})
	}
	return map[string]any{"items": out, "active": s.activeIdx}
}

// SwitchSubscription 切到另一个已保存的订阅。
func (s *CoreService) SwitchSubscription(idx int) error {
	s.subsMu.Lock()

	s.mu.RLock()
	if idx < 0 || idx >= len(s.subs) {
		s.mu.RUnlock()
		s.subsMu.Unlock()
		return fmt.Errorf("订阅序号越界: %d", idx)
	}
	meta := s.subs[idx]
	s.mu.RUnlock()

	b, err := os.ReadFile(filepath.Join(dataDir(), subFileName(meta.URL)))
	if err != nil {
		s.subsMu.Unlock()
		return fmt.Errorf("找不到该订阅的本地配置，请点刷新重新拉取: %w", err)
	}
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	res, err := subscription.Parse(b, meta.URL, meta.Insecure)
	if err != nil {
		s.subsMu.Unlock()
		return fmt.Errorf("订阅配置损坏: %w", err)
	}
	if err := s.writeSubscriptionFiles(meta.URL, res); err != nil {
		s.subsMu.Unlock()
		return err
	}

	info := subInfoFromResult(meta, res)

	s.mu.Lock()
	s.activeIdx = idx
	s.subURL = meta.URL
	s.subConfig = res.Config
	s.subRaw = b
	s.subInfo = info
	s.subTargets, s.subProviders = subscriptionTargets(res)
	s.mu.Unlock()

	s.saveSubs()
	s.subsMu.Unlock()

	_ = s.writeProcRulesYAML()
	if s.mgr != nil && s.mgr.IsRunning() {
		return s.RestartKernel()
	}
	return nil
}

// SwitchSubscriptionByURL 按 URL 切换订阅。理由同 RemoveSubscriptionByURL：
// 下标会漂移，URL 才是稳定标识。
func (s *CoreService) SwitchSubscriptionByURL(url string) error {
	url = strings.TrimSpace(url)
	s.mu.RLock()
	idx := -1
	for i, m := range s.subs {
		if m.URL == url {
			idx = i
			break
		}
	}
	s.mu.RUnlock()
	if idx < 0 {
		return fmt.Errorf("找不到该订阅（可能已被删除）")
	}
	return s.SwitchSubscription(idx)
}

// SetSubInsecure 为某个订阅开启/关闭"忽略证书校验"。
// 只改标记不重新拉取，调用方需要自己再触发一次刷新。
func (s *CoreService) SetSubInsecure(url string, insecure bool) error {
	url = strings.TrimSpace(url)
	s.mu.Lock()
	found := false
	for i := range s.subs {
		if s.subs[i].URL == url {
			s.subs[i].Insecure = insecure
			found = true
			break
		}
	}
	if s.subURL == url {
		s.subInfo.Insecure = insecure
	}
	s.mu.Unlock()
	if !found {
		return fmt.Errorf("找不到该订阅")
	}
	s.saveSubs()
	s.persistSubMeta()
	return nil
}

// CopySubscriptionURL 把订阅地址写进剪贴板。
// 手机端（iOS/Android）的代理客户端都是靠这条链接导入节点的，
// 手动从 UI 里选中复制很费劲，这里给个一键复制。
func (s *CoreService) CopySubscriptionURL(url string) error {
	url = strings.TrimSpace(url)
	if url == "" {
		return fmt.Errorf("订阅地址为空")
	}
	if s.app == nil || s.app.Clipboard == nil {
		return fmt.Errorf("剪贴板不可用")
	}
	if !s.app.Clipboard.SetText(url) {
		return fmt.Errorf("写入剪贴板失败")
	}
	return nil
}

// RemoveSubscription 删掉一个订阅。删的正好是激活的那个就自动切到剩余的第一个。
func (s *CoreService) RemoveSubscription(idx int) error {
	return s.removeSubscription(idx, "")
}

// RemoveSubscriptionByURL 按 URL 删除订阅。
// 下标会随列表变化（自动更新追加、别处删除）而失效，前端应优先用 URL 定位。
func (s *CoreService) RemoveSubscriptionByURL(url string) error {
	return s.removeSubscription(-1, strings.TrimSpace(url))
}

// removeSubscription 是删除的统一实现。expectURL 非空时在同一个锁内按 URL
// 重新定位下标，彻底避开"校验完到删除之间列表变了"的竞态。
func (s *CoreService) removeSubscription(idx int, expectURL string) error {
	s.subsMu.Lock()
	s.mu.Lock()
	if expectURL != "" {
		idx = -1
		for i, m := range s.subs {
			if m.URL == expectURL {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.mu.Unlock()
			s.subsMu.Unlock()
			return fmt.Errorf("找不到该订阅（可能已被删除）")
		}
	}
	if idx < 0 || idx >= len(s.subs) {
		n := len(s.subs)
		s.mu.Unlock()
		s.subsMu.Unlock()
		return fmt.Errorf("订阅序号越界: %d（当前共 %d 个）", idx, n)
	}
	removed := s.subs[idx]
	wasActive := removed.URL == s.subURL

	s.subs = append(s.subs[:idx], s.subs[idx+1:]...)
	if len(s.subs) == 0 {
		s.activeIdx = 0
		s.subURL = ""
		s.subConfig = nil
		s.subRaw = nil
		s.subInfo = SubInfo{}
		s.subTargets = nil
		s.subProviders = nil
	} else if wasActive {
		s.activeIdx = 0
	} else if idx < s.activeIdx {
		// 删掉排在激活订阅前面的条目，后面的都往前挪一位，
		// 不修这个下标就会指向另一个订阅。
		s.activeIdx--
	}
	remaining := len(s.subs)
	s.mu.Unlock()

	_ = os.Remove(filepath.Join(dataDir(), subFileName(removed.URL)))
	_ = os.Remove(filepath.Join(dataDir(), subscription.ProviderFileName(removed.URL)))
	s.saveSubs()

	// 删掉的不是激活订阅，当前配置不受影响，不用重启。
	if !wasActive {
		s.subsMu.Unlock()
		return nil
	}

	// 删的是当前订阅：切到剩余的第一个。
	// SwitchSubscription 会自己取 subsMu，必须先释放。
	if remaining > 0 {
		s.subsMu.Unlock()
		return s.SwitchSubscription(0)
	}
	_ = os.Remove(filepath.Join(dataDir(), subConfigFile))
	_ = os.Remove(filepath.Join(dataDir(), subMetaFile))
	s.mu.Lock()
	s.subs = []subMeta{}
	s.activeIdx = 0
	s.subURL = ""
	s.subConfig = nil
	s.subRaw = nil
	s.subInfo = SubInfo{}
	s.mu.Unlock()
	s.subsMu.Unlock()
	if s.mgr != nil && s.mgr.IsRunning() {
		return s.RestartKernel()
	}
	return nil
}

func subInfoFromMeta(m subMeta) SubInfo {
	return SubInfo{
		URL:       m.URL,
		Name:      m.Name,
		FetchedAt: m.FetchedAt,
		Insecure:  m.Insecure,
		Upload:    m.Upload,
		Download:  m.Download,
		Total:     m.Total,
		Expire:    m.Expire,
		WebPage:   m.WebPage,
		UpdateHrs: m.UpdateHrs,
	}
}

// subMetaFromResult 把解析结果映射成落盘的订阅元信息。
func subMetaFromResult(url string, res *subscription.Result) subMeta {
	return subMeta{
		URL:       url,
		Name:      res.Name,
		FetchedAt: res.FetchedAt,
		Insecure:  res.Insecure,
		Upload:    res.Upload,
		Download:  res.Download,
		Total:     res.Total,
		Expire:    res.Expire,
		WebPage:   res.WebPage,
		UpdateHrs: res.UpdateHrs,
	}
}

// subInfoFromResult 把解析结果映射成界面用的订阅信息。
// 节点/组/规则数都取解析结果，Clash 与 base64 订阅走同一套逻辑。
func subInfoFromResult(m subMeta, res *subscription.Result) SubInfo {
	info := subInfoFromMeta(m)
	info.Nodes = len(res.Nodes)
	info.Groups = len(res.Groups)
	info.Rules = res.Rules
	return info
}

// subscriptionTargets 汇总当前订阅可用的进程出口目标。
// base64 订阅的节点来自 provider，不能在配置解析阶段直接写进组，
// 只能记录策略组；节点目标交给 provider 支撑的隐藏组处理。
func subscriptionTargets(res *subscription.Result) (map[string]bool, []string) {
	targets := make(map[string]bool, len(res.Nodes)+len(res.Groups))
	if res.Format != "base64" {
		for _, n := range res.Nodes {
			targets[n.Name] = true
		}
	}
	for _, g := range res.Groups {
		targets[g] = true
	}
	return targets, append([]string(nil), res.Providers...)
}

// loadSavedSubscription 读取上次落盘的订阅，让应用离线也能直接起。
func (s *CoreService) loadSavedSubscription() {
	dir := dataDir()

	// 先把订阅列表载进来（含旧格式迁移）。
	s.loadSubs()

	s.mu.RLock()
	var meta subMeta
	if len(s.subs) > 0 {
		if s.activeIdx < 0 || s.activeIdx >= len(s.subs) {
			s.activeIdx = 0
		}
		meta = s.subs[s.activeIdx]
	}
	s.mu.RUnlock()

	// 列表为空就退回旧的单订阅文件。
	if meta.URL == "" {
		mb, err := os.ReadFile(filepath.Join(dir, subMetaFile))
		if err != nil {
			return
		}
		mb = bytes.TrimPrefix(mb, []byte{0xEF, 0xBB, 0xBF})
		if json.Unmarshal(mb, &meta) != nil || meta.URL == "" {
			return
		}
	}

	cb, err := os.ReadFile(filepath.Join(dir, subFileName(meta.URL)))
	if err != nil {
		// 旧布局：配置直接放在 subscription.yaml。
		cb, err = os.ReadFile(filepath.Join(dir, subConfigFile))
		if err != nil {
			return
		}
	}
	cb = bytes.TrimPrefix(cb, []byte{0xEF, 0xBB, 0xBF})
	res, err := subscription.Parse(cb, meta.URL, meta.Insecure)
	if err != nil {
		s.dbg("load saved subscription failed: %v", err)
		return
	}
	if err := s.writeSubscriptionFiles(meta.URL, res); err != nil {
		s.dbg("write saved subscription failed: %v", err)
		return
	}

	info := subInfoFromResult(meta, res)

	s.mu.Lock()
	s.subURL = meta.URL
	s.subConfig = res.Config
	s.subRaw = cb
	s.subInfo = info
	s.subTargets, s.subProviders = subscriptionTargets(res)
	s.mu.Unlock()
}

// Subscribe 拉取订阅、落盘，并重启内核让新节点生效。
func (s *CoreService) Subscribe(url string) error {
	return s.subscribe(url, "")
}

// errSubscriptionChanged 表示等待网络期间用户切换了订阅，本次结果必须放弃，
// 不能把用户刚切到的订阅又覆盖回去。
var errSubscriptionChanged = errors.New("订阅已在等待期间切换，本次结果已放弃")

// fetchSubscription 是网络拉取的注入点，测试用它制造"下载尚未返回"的窗口。
var fetchSubscription = subscription.Fetch

// subscribe 内部实现。expectActive 非空时，要求提交那一刻激活订阅仍是它。
func (s *CoreService) subscribe(url, expectActive string) error {
	url = strings.TrimSpace(url)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// 只有用户为这个订阅主动开过"忽略证书校验"才降级，默认走严格校验。
	s.mu.RLock()
	allowInsecure := false
	for _, m := range s.subs {
		if m.URL == url {
			allowInsecure = m.Insecure
			break
		}
	}
	s.mu.RUnlock()

	// 网络下载不持有 subsMu：刷新失败时其他订阅操作不能被卡住。
	res, err := fetchSubscription(ctx, url, allowInsecure)
	if err != nil {
		s.mu.Lock()
		s.subInfo.Error = err.Error()
		s.mu.Unlock()
		return err
	}

	return s.applySubscriptionExpect(url, res, expectActive)
}

// applySubscription 把已拉取/解析好的订阅落盘并设为激活。
// 单独抽出来供自动更新复用：避免自动更新时再拉一次同样的内容。
func (s *CoreService) applySubscription(url string, res *subscription.Result) error {
	return s.applySubscriptionExpect(url, res, "")
}

// applySubscriptionExpect 的 expectActive 用于刷新/自动更新：
// 提交前若发现激活订阅已经变了，放弃本次激活，只保留已下载内容的元信息更新。
//
// 落盘与内存提交都在 subsMu 内完成，因此"刷新 A"与"切换 B"不会交错；
// 内核重启在释放 subsMu 之后执行，避免长时间持锁。
func (s *CoreService) applySubscriptionExpect(url string, res *subscription.Result, expectActive string) error {
	s.subsMu.Lock()

	if expectActive != "" && s.currentSubURL() != expectActive {
		s.subsMu.Unlock()
		s.dbg("订阅 %s 的刷新结果已过期（激活订阅已切换），放弃激活", url)
		return errSubscriptionChanged
	}

	dir := dataDir()
	if err := s.writeSubscriptionFiles(url, res); err != nil {
		s.subsMu.Unlock()
		return err
	}
	// 同时维护一份"当前订阅"，兼容旧路径与迁移。
	if err := writeFileAtomic(filepath.Join(dir, subConfigFile), res.Raw, 0o600); err != nil {
		s.subsMu.Unlock()
		return fmt.Errorf("保存当前订阅失败: %w", err)
	}

	meta := subMetaFromResult(url, res)
	if mb, err := json.MarshalIndent(meta, "", "  "); err == nil {
		if err := writeFileAtomic(filepath.Join(dir, subMetaFile), mb, 0o600); err != nil {
			s.subsMu.Unlock()
			return fmt.Errorf("保存订阅元信息失败: %w", err)
		}
	}

	s.mu.Lock()
	// 已存在就更新，不存在就追加为新订阅并设为激活。
	idx := -1
	for i, m := range s.subs {
		if m.URL == url {
			idx = i
			break
		}
	}
	if idx >= 0 {
		// 用户在等待网络期间可能改了"忽略证书校验"，以内存中的最新意图为准，
		// 不能被本次下载开始时的旧值覆盖。
		meta.Insecure = s.subs[idx].Insecure
		s.subs[idx] = meta
	} else {
		s.subs = append(s.subs, meta)
		idx = len(s.subs) - 1
	}
	s.activeIdx = idx
	s.subURL = url
	s.subConfig = res.Config
	s.subRaw = res.Raw
	s.subInfo = subInfoFromResult(meta, res)
	s.subTargets, s.subProviders = subscriptionTargets(res)
	s.mu.Unlock()

	s.saveSubs()
	s.subsMu.Unlock()

	// 订阅里的组名可能变了，进程规则的出口要跟着重写。
	_ = s.writeProcRulesYAML()

	// 内核没在跑就只落盘，等用户自己启动。
	if s.mgr != nil && s.mgr.IsRunning() {
		return s.RestartKernel()
	}
	return nil
}

// currentSubURL 读当前激活订阅地址。
func (s *CoreService) currentSubURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.subURL
}

// Subscription 返回当前订阅的元信息。
func (s *CoreService) Subscription() SubInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.subInfo
}

// RefreshSubscription 用已保存的地址重新拉取。订阅内容会变（换节点、改规则），
// 所以这个操作是必需的而不是锦上添花。
func (s *CoreService) RefreshSubscription() error {
	s.mu.RLock()
	url := s.subURL
	s.mu.RUnlock()
	if url == "" {
		return fmt.Errorf("还没有添加订阅")
	}
	// 等待网络期间用户可能切走订阅：提交时要求激活订阅仍是它。
	return s.subscribe(url, url)
}

// ClearSubscription 移除订阅，回到内置的直连配置。
func (s *CoreService) ClearSubscription() error {
	dir := dataDir()
	s.subsMu.Lock()
	s.mu.RLock()
	url := s.subURL
	s.mu.RUnlock()
	_ = os.Remove(filepath.Join(dir, subConfigFile))
	_ = os.Remove(filepath.Join(dir, subMetaFile))
	if url != "" {
		_ = os.Remove(filepath.Join(dir, subscription.ProviderFileName(url)))
	}

	s.mu.Lock()
	s.subURL = ""
	s.subConfig = nil
	s.subInfo = SubInfo{}
	s.mu.Unlock()
	s.subsMu.Unlock()

	if s.mgr != nil && s.mgr.IsRunning() {
		return s.RestartKernel()
	}
	return nil
}

// allProxies 合并内核 /proxies 与 /providers/proxies。
// base64 订阅的节点只存在于 provider 里，不合并就看不到节点、
// 批量测速和托盘快速切换也会漏掉它们。owner 记录节点属于哪个 provider。
func (s *CoreService) allProxies(ctx context.Context) (map[string]kernel.Proxy, map[string]string, error) {
	if s.api == nil {
		return nil, nil, fmt.Errorf("内核未就绪")
	}
	proxies, err := s.api.Proxies(ctx)
	if err != nil {
		return nil, nil, err
	}
	providers, err := s.api.ProviderProxies(ctx)
	if err != nil {
		// 老版本内核没有 provider 接口时退化为普通节点，不影响主功能。
		return proxies, nil, nil
	}
	owner := make(map[string]string)
	for providerName, list := range providers {
		for _, p := range list {
			if _, exists := proxies[p.Name]; !exists {
				proxies[p.Name] = p
			}
			owner[p.Name] = providerName
		}
	}
	return proxies, owner, nil
}

// Nodes 从内核读取实时节点与策略组，附带最近一次延迟。
func (s *CoreService) Nodes() ([]NodeView, error) {
	out := []NodeView{}
	if s.api == nil {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	proxies, _, err := s.allProxies(ctx)
	if err != nil {
		return out, err
	}

	groupTypes := map[string]bool{
		"Selector": true, "URLTest": true, "Fallback": true, "LoadBalance": true,
	}
	for _, p := range proxies {
		// 进程自定义出口的隐藏组不当作普通策略组展示。
		if strings.HasPrefix(p.Name, configgen.ProcessGroupPrefix) {
			continue
		}
		delay := 0
		if len(p.History) > 0 {
			delay = p.History[len(p.History)-1].Delay
		}
		out = append(out, NodeView{
			Name:  p.Name,
			Type:  p.Type,
			Delay: delay,
			Group: groupTypes[p.Type],
			Now:   p.Now,
			Count: len(p.All),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Group != out[j].Group {
			return out[i].Group
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// SelectNode 在策略组里切到指定节点。
func (s *CoreService) SelectNode(group, name string) error {
	if s.api == nil {
		return fmt.Errorf("内核未就绪")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := s.api.Select(ctx, group, name); err != nil {
		return err
	}
	// 只有真正切成功才记，避免把不存在的节点写进状态
	s.rememberSelection(group, name)
	return nil
}

// rememberSelection 记住用户手选的出口。
func (s *CoreService) rememberSelection(group, name string) {
	if group == "" || name == "" {
		return
	}
	s.mu.Lock()
	if s.selections == nil {
		s.selections = map[string]string{}
	}
	s.selections[group] = name
	s.mu.Unlock()
	s.saveAppState()
}

// restoreSelections 开机/重启内核后把用户上次选的节点写回去。
// 节点已从订阅里消失时（订阅更新过）Select 会失败，忽略并记日志即可。
func (s *CoreService) restoreSelections() {
	s.mu.RLock()
	saved := make(map[string]string, len(s.selections))
	for k, v := range s.selections {
		saved[k] = v
	}
	s.mu.RUnlock()
	if len(saved) == 0 || s.api == nil {
		return
	}
	for group, node := range saved {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := s.api.Select(ctx, group, node)
		cancel()
		if err != nil {
			s.dbg("恢复节点选择失败 %s -> %s: %v", group, node, err)
		}
	}
}

// TestNode 对单个节点发起延迟测试，返回毫秒；失败返回 -1。
func (s *CoreService) TestNode(name string) int {
	if s.api == nil {
		return -1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d, err := s.api.Delay(ctx, name, "https://www.gstatic.com/generate_204", 5000)
	if err == nil && d > 0 {
		return d
	}

	// base64 订阅的节点不在 /proxies 里，普通测速会 404，
	// 需要按所属 provider 走专门的单节点测速接口。
	_, owner, oerr := s.allProxies(ctx)
	if oerr != nil || owner[name] == "" {
		return -1
	}
	d, err = s.api.DelayProviderProxy(ctx, owner[name], name, "https://www.gstatic.com/generate_204", 5000)
	if err != nil || d <= 0 {
		return -1
	}
	return d
}

// TestAllNodes 并发测试所有叶子节点的延迟，返回 节点名 → 毫秒（-1 表示不通）。
//
// 并发度限制在 8：机场一般有 30+ 节点，全放开会把本地连接表打满，
// 而且测出来的延迟也不准（互相抢带宽）。
func (s *CoreService) TestAllNodes() map[string]int {
	out := map[string]int{}
	if s.api == nil {
		return out
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	proxies, owner, err := s.allProxies(ctx)
	cancel()
	if err != nil {
		return out
	}

	var names []string
	for name, p := range proxies {
		if builtinGroupNames[name] {
			continue
		}
		switch p.Type {
		case "Selector", "URLTest", "Fallback", "LoadBalance":
			continue // 策略组不是节点
		}
		names = append(names, name)
	}
	sort.Strings(names)

	const concurrency = 8
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex

	for _, name := range names {
		wg.Add(1)
		sem <- struct{}{}
		n := name // 显式拷贝：闭包要按轮次捕获，不能指向循环变量
		s.goSafe("节点测速", func() {
			defer wg.Done()
			defer func() { <-sem }()
			c, cc := context.WithTimeout(context.Background(), 15*time.Second)
			defer cc()

			var d int
			var err error
			if provider := owner[n]; provider != "" {
				d, err = s.api.DelayProviderProxy(c, provider, n, "https://www.gstatic.com/generate_204", 5000)
			} else {
				d, err = s.api.Delay(c, n, "https://www.gstatic.com/generate_204", 5000)
			}

			mu.Lock()
			var v int
			if err != nil || d <= 0 {
				v = -1
			} else {
				v = d
			}
			out[n] = v
			mu.Unlock()
			s.recordDelay(n, int32(v))
		})
	}
	wg.Wait()
	return out
}

// ResolveTargets 把一批 IP 解析成地理位置，给地图标注连接目标用。
// 返回 {ip: {"country": "US", "lon": -98, "lat": 39}}，查不到的不含在内。
func (s *CoreService) ResolveTargets(ips []string) map[string]any {
	out := map[string]any{}
	if s.geoDB == nil || len(ips) == 0 {
		return out
	}
	// 去重。一批连接经常指向同一个 CDN IP，没必要查多次。
	seen := make(map[string]bool, len(ips))
	for _, ip := range ips {
		ip = strings.TrimSpace(ip)
		if ip == "" || seen[ip] {
			continue
		}
		seen[ip] = true

		cc := s.geoDB.Country(ip)
		if cc == "" {
			continue
		}
		lon, lat, ok := geoip.Location(cc)
		if !ok {
			continue
		}
		out[ip] = map[string]any{"country": cc, "lon": lon, "lat": lat}
	}
	return out
}

// ---------- 按程序分流 ----------

const (
	procRulesJSON   = "process-rules.json"
	procIgnoredJSON = "process-ignored.json"
	siteRulesJSON   = "site-rules.json"
	procDirectYAML  = "process-direct.yaml"
	procProxyYAML   = "process-proxy.yaml"
	procDirectProv  = "pp-direct"
	procProxyProv   = "pp-proxy"
)

// SiteRule 是一条按网站分流规则。
// Type 取 "suffix"（域名后缀）/ "exact"（精确域名）；
// Policy 取 "direct" / "proxy"（主策略组）/ "target:<节点或策略组>"。
type SiteRule struct {
	Domain string `json:"domain"`
	Type   string `json:"type"`
	Policy string `json:"policy"`
}

const (
	siteRuleSuffix = "suffix"
	siteRuleExact  = "exact"
)

// 常见系统进程，永远不用提示。
// 用户对 svchost.exe 做选择没有意义，只会制造噪音。
var systemProcWhitelist = map[string]bool{
	"system": true, "svchost.exe": true, "services.exe": true,
	"lsass.exe": true, "csrss.exe": true, "wininit.exe": true,
	"winlogon.exe": true, "dllhost.exe": true, "runtimebroker.exe": true,
	"smartscreen.exe": true, "msedgewebview2.exe": true, "conhost.exe": true,
	"fontdrvhost.exe": true, "audiodg.exe": true, "sihost.exe": true,
	"dwm.exe": true, "securityhealthservice.exe": true, "msmpeng.exe": true,
	"searchindexer.exe": true, "wermgr.exe": true, "taskhostw.exe": true,
	"explorer.exe": true, "ctfmon.exe": true,
}

// mihomo 内置的组/节点名，测速和分流时都要排除掉。
var builtinGroupNames = map[string]bool{
	"GLOBAL": true, "DIRECT": true, "REJECT": true, "REJECT-DROP": true,
	"COMPATIBLE": true, "PASS": true, "PASS-RULE": true, "PROXY": true,
}

// 策略组识别放在 configgen 里，配置生成和规则渲染都要用同一套判断。

// normalizeProcRules 把旧版「仅 EXE 名」的键迁移为稳定的身份键。
//
// 旧数据：chrome.exe
// 新数据：name:chrome.exe / path:C:\Apps\Chrome\chrome.exe
//
// 无法安全写入规则的键（例如含逗号的路径）会被丢弃，并在调用方记录日志。
func normalizeProcRules(in map[string]string) (map[string]string, bool) {
	out := make(map[string]string, len(in))
	keys := make([]string, 0, len(in))
	for key := range in {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	changed := false
	seen := make(map[string]bool, len(in))
	for _, raw := range keys {
		ident, ok := procid.ParseKey(raw)
		if !ok {
			changed = true
			continue
		}
		if ident.Key != raw {
			changed = true
		}
		// 路径身份大小写不敏感：仅大小写不同的键必须先合并，
		// 否则内核里会出现两条指向同一路径的规则。
		fold := strings.ToLower(ident.Key)
		if seen[fold] {
			changed = true
			continue
		}
		seen[fold] = true
		out[ident.Key] = in[raw]
	}
	return out, changed
}

// persistProcRules 把当前规则表作为新版本发布。调用方负责处理写失败。
func (s *CoreService) persistProcRules() error {
	return s.publishProcRules(s.ProcessRules())
}

func (s *CoreService) loadProcRules() {
	// 优先加载已发布且哈希校验通过的 generation；这一代三个文件必定同源。
	if paths, rules, ok := s.resolvePublishedProcRules(); ok {
		s.setProcGenPaths(paths)
		s.applyLoadedProcRules(rules)
		return
	}

	// 没有可用 generation：回退旧版平铺文件（兼容升级前的数据）。
	s.setProcGenPaths(nil)
	path := filepath.Join(dataDir(), procRulesJSON)
	var m map[string]string
	state, err := readConfigJSON(path, &m)
	if state == configMissing {
		return
	}
	if state != configOK {
		s.reportConfigProblem(path, state, err)
		return
	}
	s.applyLoadedProcRules(m)
}

func (s *CoreService) applyLoadedProcRules(m map[string]string) {
	normalized, changed := normalizeProcRules(m)

	s.mu.Lock()
	s.procRules = normalized
	s.mu.Unlock()

	if changed {
		s.dbg("进程规则已迁移为路径/名称身份键（%d 条）", len(normalized))
		if err := s.persistProcRules(); err != nil {
			s.dbg("persist migrated process rules failed: %v", err)
		}
	}
}

func normalizeSiteRuleList(in []SiteRule) []SiteRule {
	out := make([]SiteRule, 0, len(in))
	seen := map[string]bool{}
	for _, r := range in {
		domain, err := normalizeSiteDomain(r.Domain)
		if err != nil {
			continue
		}
		ruleType, err := normalizeSiteRuleType(r.Type)
		if err != nil {
			continue
		}
		policy := strings.TrimSpace(r.Policy)
		switch {
		case policy == "direct" || policy == "proxy":
		case strings.HasPrefix(policy, processTargetPrefix):
		default:
			continue
		}
		key := ruleType + "|" + domain
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, SiteRule{Domain: domain, Type: ruleType, Policy: policy})
	}
	return out
}

func (s *CoreService) loadSiteRules() {
	path := filepath.Join(dataDir(), siteRulesJSON)
	var stored []SiteRule
	state, err := readConfigJSON(path, &stored)
	if state == configMissing {
		return
	}
	if state != configOK {
		s.reportConfigProblem(path, state, err)
		return
	}
	s.mu.Lock()
	s.siteRules = normalizeSiteRuleList(stored)
	s.mu.Unlock()
}

func (s *CoreService) persistSiteRules(rules []SiteRule) error {
	mb, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dataDir(), siteRulesJSON), mb, 0o600)
}

// loadIgnored 读取"用户已经选择不再提示"的进程列表。
// 这个列表是必要的：否则每次开机重启应用，老进程又会被当成新的问一遍。
func (s *CoreService) loadIgnored() {
	path := filepath.Join(dataDir(), procIgnoredJSON)
	var m []string
	state, err := readConfigJSON(path, &m)
	if state == configMissing {
		return
	}
	if state != configOK {
		s.reportConfigProblem(path, state, err)
		return
	}
	s.mu.Lock()
	s.ignored = make(map[string]bool, len(m))
	for _, p := range m {
		s.ignored[p] = true
	}
	s.mu.Unlock()
}

// IgnoreProcess 把某个程序加入忽略名单，之后不再提示。
func (s *CoreService) IgnoreProcess(proc string) error {
	proc = sanitizeProcName(proc)
	if proc == "" {
		return fmt.Errorf("进程名为空或含有非法字符")
	}
	s.mu.Lock()
	if s.ignored == nil {
		s.ignored = map[string]bool{}
	}
	s.ignored[proc] = true
	snapshot := make([]string, 0, len(s.ignored))
	for p := range s.ignored {
		snapshot = append(snapshot, p)
	}
	s.mu.Unlock()
	sort.Strings(snapshot)
	if mb, err := json.MarshalIndent(snapshot, "", "  "); err == nil {
		if err := writeFileAtomic(filepath.Join(dataDir(), procIgnoredJSON), mb, 0o644); err != nil {
			return fmt.Errorf("保存忽略列表失败: %w", err)
		}
	}
	return nil
}

func (s *CoreService) IgnoredProcesses() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.ignored))
	for p := range s.ignored {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// sanitizeProcName 校验进程名是否能安全地写进 PROCESS-NAME 规则。
//
// 规则格式是逗号分隔的（PROCESS-NAME,<name>,<policy>），所以进程名里
// 不能有逗号和换行。Windows 文件名是**允许**逗号的，`a,b.exe` 是合法
// 文件名——如果直接拼进规则文件，会被解析成三段，规则结构就毁了。
//
// 返回空串表示这个进程名不能用。
func sanitizeProcName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if strings.ContainsAny(name, ",\n\r\t\x00") {
		return ""
	}
	// 进程名不该带路径分隔符，带了说明来源异常。
	if strings.ContainsAny(name, `/\`) {
		return ""
	}
	return name
}

// renderProcRulesPayload 把进程策略渲染成两个 rule-provider 的 payload。
//
// 路径身份生成 PROCESS-PATH，名称身份生成 PROCESS-NAME。无法安全写入
// 规则的键（例如含逗号的路径）会被跳过；迁移阶段已记录相应日志。
func renderProcRulesPayload(rules map[string]string) (proxyYAML, directYAML string) {
	var proxyPayloads, directPayloads []string

	keys := make([]string, 0, len(rules))
	for key := range rules {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		policy := rules[key]
		if policy != "proxy" && policy != "direct" {
			continue
		}
		ident, ok := procid.ParseKey(key)
		if !ok {
			continue
		}
		payload, err := ident.RulePayload()
		if err != nil {
			continue
		}
		if policy == "proxy" {
			proxyPayloads = append(proxyPayloads, payload)
		} else {
			directPayloads = append(directPayloads, payload)
		}
	}

	render := func(items []string) string {
		if len(items) == 0 {
			return "payload: []\n"
		}
		lines := make([]string, 0, len(items))
		for _, p := range items {
			lines = append(lines, "  - "+p)
		}
		return "payload:\n" + strings.Join(lines, "\n") + "\n"
	}
	return render(proxyPayloads), render(directPayloads)
}

// writeProcRulesYAML 把进程策略渲染成两个 rule-provider 文件。
//
// 为什么拆成两个：mihomo 的 classical provider 里 payload **不能自带出口策略**，
// 实测把 `PROCESS-NAME,curl.exe,REJECT` 写进去会被完全忽略、一律走外层的策略。
// 所以按"直连 / 代理"分文件，出口由配置里的 RULE-SET 指定。
func (s *CoreService) writeProcRulesYAML() error {
	s.mu.RLock()
	snapshot := make(map[string]string, len(s.procRules))
	for k, v := range s.procRules {
		snapshot[k] = v
	}
	s.mu.RUnlock()
	return s.publishProcRules(snapshot)
}

// persistProcRuleSnapshot 把一份候选规则表作为新版本发布（JSON + 两个 provider）。
// 三个文件先写到同一 generation 目录并校验，最后才原子发布 manifest；
// 中途失败时 current.json 不变，旧版本继续可用。
func (s *CoreService) persistProcRuleSnapshot(rules map[string]string) error {
	return s.publishProcRules(rules)
}

// writeProcRuleSnapshotFiles 写旧版平铺 provider 文件。
// 只作为降级兼容，当前版本通过 procgen 读取。
func (s *CoreService) writeProcRuleSnapshotFiles(rules map[string]string) error {
	proxyYAML, directYAML := renderProcRulesPayload(rules)

	dir := dataDir()
	if err := writeFileAtomic(filepath.Join(dir, procProxyYAML), []byte(proxyYAML), 0o644); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, procDirectYAML), []byte(directYAML), 0o644)
}

// ---------- 运行状态持久化 ----------

func (s *CoreService) loadAppState() {
	path := filepath.Join(dataDir(), appStateFile)
	var st appState
	state, err := readConfigJSON(path, &st)
	// 配置损坏时不能静默按空配置继续：TUN/系统代理/WinHTTP 的恢复线索
	// 都在这份文件里，必须保留原文件并明确告诉用户。
	if state == configMissing {
		s.mu.Lock()
		s.mode = "rule"
		s.mu.Unlock()
		return
	}
	if state != configOK {
		s.reportConfigProblem(path, state, err)
		s.mu.Lock()
		s.mode = "rule"
		s.mu.Unlock()
		return
	}
	if configVersionUnsupported(st.Version) {
		s.reportConfigProblem(path, configUnsupported, nil)
		s.mu.Lock()
		s.mode = "rule"
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.restoreTUN = st.TUN
	// tunOn 是配置生成的实际依据，启动时必须跟着恢复态同步，
	// 否则上次开着 TUN 的用户这次启动配置里会没有 TUN。
	s.tunOn = st.TUN
	// 非管理员启动建不了虚拟网卡，界面不能显示"TUN 已开启"。
	// restoreTUN 保留原意，等用户提权重启后仍能按上次的意图恢复。
	if !s.admin() {
		s.tunOn = false
	}
	s.selections = st.Selections
	if s.selections == nil {
		s.selections = map[string]string{}
	}
	s.restoreProxy = st.ProxyOn
	s.tunPrevProxyOn = st.TunPrevProxyOn
	if st.TunPrevRegistry != nil {
		s.tunPrevRegistry = *st.TunPrevRegistry
	} else {
		s.tunPrevRegistry = proxyBackup{}
	}
	if st.TunAfterDisable != nil {
		s.tunAfterDisable = *st.TunAfterDisable
	} else {
		s.tunAfterDisable = proxyBackup{}
	}
	s.tunProxyPending = st.TunProxyPending
	s.tunRestoreTxn = st.TunRestoreTxn
	s.winHTTPPending = st.WinHTTPPending
	s.winHTTPBackup = append([]byte(nil), st.WinHTTPBackup...)
	s.smartRouting = st.SmartRouting
	s.winX, s.winY, s.winW, s.winH = st.WinX, st.WinY, st.WinW, st.WinH
	if st.HomeLon != nil && st.HomeLat != nil {
		s.homeLon, s.homeLat = *st.HomeLon, *st.HomeLat
	}
	if st.HomeLabel != "" {
		s.homeLabel = st.HomeLabel
	}
	if st.Favorites != nil {
		s.favorites = st.Favorites
	} else {
		s.favorites = make(map[string]bool)
	}
	// 向导进度原样恢复。不做任何"补齐"：缺失就是从未开始，
	// 由 GetWizardInfo 统一决定要不要弹、从哪一步接上。
	s.wizardPhase = st.WizardPhase
	s.wizardStep = st.WizardStep
	s.wizardMode = st.WizardMode
	s.wizardNet = st.WizardNet
	s.wizardDone = st.WizardDoneAt
	switch st.Mode {
	case "rule", "global", "direct":
		s.mode = st.Mode
	default:
		s.mode = "rule"
	}
	s.mu.Unlock()
}

// dbg 把关键生命周期事件追加到 debug.log。
// GUI 进程没有控制台，内核反复重启这类问题事后只能靠这份记录定位。
func (s *CoreService) dbg(format string, a ...any) {
	line := fmt.Sprintf("[%s] %s\n", time.Now().Format("01-02 15:04:05"), fmt.Sprintf(format, a...))
	f, err := os.OpenFile(filepath.Join(dataDir(), "debug.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > 2<<20 {
		// 超过 2MB 重置，避免无限增长
		_ = f.Truncate(0)
	}
	_, _ = f.WriteString(line)
}

// saveAppState 实时落盘。不攒到退出时再写——崩溃也能恢复上次的状态。
//
// 落盘失败不能只写 debug.log：GUI 进程里没人看得到那份日志，用户只会
// 发现"重启后设置回退了"。首次失败通过 bootErr 显示一次，成功一次后
// 复位，后续再失败会重新提示，但同一轮失败不会刷屏。
func (s *CoreService) saveAppState() {
	err := s.saveAppStateErr()
	if err == nil {
		s.mu.Lock()
		s.saveStateWarned = false
		s.mu.Unlock()
		return
	}
	s.dbg("save app state failed: %v", err)
	s.mu.Lock()
	warned := s.saveStateWarned
	s.saveStateWarned = true
	s.mu.Unlock()
	if !warned {
		s.appendBootErr("配置保存失败，重启后会丢失本次修改: " + err.Error())
	}
}

// appStateWriter 便于测试注入落盘故障；生产环境为 writeFileAtomic。
// TUN 快照的"删除"就是一次 app-state 落盘，必须能验证删除失败时的行为。
var appStateWriter = writeFileAtomic

// saveAppStateErr 与 saveAppState 相同，但把落盘错误返回给调用方。
// TUN 相关的恢复依据必须在改注册表之前确认写盘成功，不能只记一条日志。
func (s *CoreService) saveAppStateErr() error {
	s.mu.RLock()
	lon, lat := s.homeLon, s.homeLat
	// 拷贝一份收藏表。直接传 map 引用会让 json.Marshal 在锁外读取，
	// 与并发的 ToggleFavorite 写入构成 map 并发读写，极少数情况下会直接 panic。
	favorites := make(map[string]bool, len(s.favorites))
	for k, v := range s.favorites {
		favorites[k] = v
	}
	selections := make(map[string]string, len(s.selections))
	for k, v := range s.selections {
		selections[k] = v
	}
	winBackup := append([]byte(nil), s.winHTTPBackup...)
	st := appState{
		TUN:             s.tunOn,
		ProxyOn:         s.proxyOn,
		Mode:            s.mode,
		TunPrevProxyOn:  s.tunPrevProxyOn,
		TunProxyPending: s.tunProxyPending,
		WinX:            s.winX,
		WinY:            s.winY,
		WinW:            s.winW,
		WinH:            s.winH,
		Favorites:       favorites,
		WinHTTPBackup:   winBackup,
		WinHTTPPending:  s.winHTTPPending,
		SmartRouting:    s.smartRouting,
		Selections:      selections,
		HomeLon:         &lon,
		HomeLat:         &lat,
		HomeLabel:       s.homeLabel,
		WizardPhase:     s.wizardPhase,
		WizardStep:      s.wizardStep,
		WizardMode:      s.wizardMode,
		WizardNet:       s.wizardNet,
		WizardDoneAt:    s.wizardDone,
		Version:         currentConfigVersion,
	}
	if s.tunPrevRegistry.Saved {
		reg := s.tunPrevRegistry
		st.TunPrevRegistry = &reg
	}
	if s.tunAfterDisable.Saved {
		after := s.tunAfterDisable
		st.TunAfterDisable = &after
	}
	if s.tunRestoreTxn != nil {
		txn := *s.tunRestoreTxn
		st.TunRestoreTxn = &txn
	}
	s.mu.RUnlock()
	if st.Mode == "" {
		st.Mode = "rule"
	}
	mb, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return appStateWriter(filepath.Join(dataDir(), appStateFile), mb, 0o600)
}

// SaveWindowBounds 记住窗口位置和大小。
func (s *CoreService) SaveWindowBounds(x, y, w, h int) {
	s.mu.Lock()
	s.winX, s.winY, s.winW, s.winH = x, y, w, h
	s.mu.Unlock()
	s.saveAppState()
}

// WindowBounds 返回上次保存的窗口位置和大小。
func (s *CoreService) WindowBounds() (x, y, w, h int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.winX, s.winY, s.winW, s.winH
}

// ---------- 订阅自动更新 ----------

// persistSubMeta 把订阅元信息写盘。自动更新时不拉配置、也要刷新已用流量，
// 所以这条路径必须能单独写 meta。
func (s *CoreService) persistSubMeta() {
	s.mu.RLock()
	m := subMeta{
		URL:       s.subURL,
		Name:      s.subInfo.Name,
		FetchedAt: s.subInfo.FetchedAt,
		Insecure:  s.subInfo.Insecure,
		Upload:    s.subInfo.Upload,
		Download:  s.subInfo.Download,
		Total:     s.subInfo.Total,
		Expire:    s.subInfo.Expire,
		WebPage:   s.subInfo.WebPage,
		UpdateHrs: s.subInfo.UpdateHrs,
	}
	s.mu.RUnlock()
	if mb, err := json.MarshalIndent(m, "", "  "); err == nil {
		if err := writeFileAtomic(filepath.Join(dataDir(), subMetaFile), mb, 0o600); err != nil {
			s.dbg("save subscription meta failed: %v", err)
		}
	}
}

// startAutoUpdate 定期检查订阅是否该更新了。
// 机场通过 profile-update-interval 头告诉我们拉取间隔（通常 24 小时），
// 我们用 10 分钟的粗粒度去对表，够了。
func (s *CoreService) startAutoUpdate() {
	s.goSafe("订阅自动更新", func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for range t.C {
			if s.Quitting() {
				return
			}
			// 解析机场返回的配置是最容易出问题的一步（不可信输入），
			// 单轮异常不能让自动更新永久停摆
			s.tickSafe("订阅自动更新", s.maybeAutoRefresh)
		}
	})
}

// maybeAutoRefresh 检查全部订阅的更新间隔，而不只是当前激活的那个。
// 非激活订阅也各自更新原文与配额信息，切换过去时直接就是新内容；
// 只有激活订阅内容真的变了才重启内核，避免无谓断连。
func (s *CoreService) maybeAutoRefresh() {
	s.mu.RLock()
	subs := append([]subMeta(nil), s.subs...)
	s.mu.RUnlock()

	for _, m := range subs {
		if m.URL == "" || m.UpdateHrs <= 0 || m.FetchedAt == 0 {
			continue
		}
		if time.Since(time.UnixMilli(m.FetchedAt)) < time.Duration(m.UpdateHrs)*time.Hour {
			continue
		}
		if s.Quitting() {
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		res, err := fetchSubscription(ctx, m.URL, m.Insecure)
		cancel()
		if err != nil {
			s.dbg("auto refresh skipped (%s): %v", m.URL, err)
			continue
		}

		// 用户可能在等待网络期间切走了订阅，别把旧的激活订阅又抢回来。
		s.mu.RLock()
		active := s.subURL
		old := append([]byte(nil), s.subRaw...)
		s.mu.RUnlock()

		if m.URL != active {
			s.applyInactiveSubscription(m.URL, res)
			continue
		}
		if bytes.Equal(old, res.Raw) {
			s.updateActiveSubMeta(m.URL, res)
			continue
		}
		if err := s.applySubscriptionExpect(m.URL, res, m.URL); err != nil {
			if !errors.Is(err, errSubscriptionChanged) {
				s.dbg("auto refresh apply failed: %v", err)
			}
			continue
		}
		// 让前端知道这次是自动更新，不是用户手动刷新。
		if s.app != nil {
			s.app.Event.Emit("sub-auto-updated", res.Name)
		}
	}
}

// updateActiveSubMeta 内容没变时只刷新配额与时间戳，不重启内核。
func (s *CoreService) updateActiveSubMeta(url string, res *subscription.Result) {
	meta := subMetaFromResult(url, res)
	s.subsMu.Lock()
	s.mu.Lock()
	for i := range s.subs {
		if s.subs[i].URL == url {
			// 拉取期间用户可能经 SetSubInsecure 改过证书校验开关，
			// 必须保留内存里的最新值（与 applySubscriptionExpect 一致），
			// 不能用拉取开始时的旧值回写覆盖。
			meta.Insecure = s.subs[i].Insecure
			s.subs[i] = meta
			break
		}
	}
	if s.subURL == url {
		s.subInfo.Name = meta.Name
		s.subInfo.FetchedAt = meta.FetchedAt
		s.subInfo.Upload = meta.Upload
		s.subInfo.Download = meta.Download
		s.subInfo.Total = meta.Total
		s.subInfo.Expire = meta.Expire
		s.subInfo.UpdateHrs = meta.UpdateHrs
	}
	s.mu.Unlock()

	s.saveSubs()
	s.persistSubMeta()
	s.subsMu.Unlock()
}

// applyInactiveSubscription 更新非激活订阅的原文与元信息，不动内核。
func (s *CoreService) applyInactiveSubscription(url string, res *subscription.Result) {
	s.subsMu.Lock()
	if err := s.writeSubscriptionFiles(url, res); err != nil {
		s.subsMu.Unlock()
		s.dbg("auto refresh save failed (%s): %v", url, err)
		return
	}

	meta := subMetaFromResult(url, res)
	s.mu.Lock()
	idx := -1
	for i := range s.subs {
		if s.subs[i].URL == url {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		s.subsMu.Unlock()
		return
	}
	s.subs[idx] = meta
	becameActive := s.subURL == url
	s.mu.Unlock()
	s.saveSubs()
	s.subsMu.Unlock()

	if becameActive {
		// 等待网络期间用户切到了这个订阅，需要走激活路径重启内核。
		if err := s.applySubscription(url, res); err != nil {
			s.dbg("auto refresh activate failed: %v", err)
		}
	}
}

// ---------- 网站分流 ----------

// SmartRouting 返回是否开启内置国内外分流。
func (s *CoreService) SmartRouting() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.smartRouting
}

// SetSmartRouting 开关「国内直连、其余走订阅规则」。
func (s *CoreService) SetSmartRouting(on bool) error {
	s.mu.Lock()
	old := s.smartRouting
	s.smartRouting = on
	s.mu.Unlock()
	if old == on {
		return nil
	}
	s.saveAppState()
	if err := s.applyGeneratedConfig(); err != nil {
		// 配置没生效就恢复开关，避免界面与实际不一致。
		s.mu.Lock()
		s.smartRouting = old
		s.mu.Unlock()
		s.saveAppState()
		return err
	}
	return nil
}

// SiteRules 返回当前网站分流规则（副本）。
func (s *CoreService) SiteRules() []SiteRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SiteRule, len(s.siteRules))
	copy(out, s.siteRules)
	return out
}

// SetSiteRule 新增或更新一条「域名后缀」规则（兼容旧调用）。
func (s *CoreService) SetSiteRule(domain, policy string) error {
	return s.SetSiteRuleWithType(domain, siteRuleSuffix, policy)
}

// SetSiteRuleWithType 新增或更新一条网站规则。
// ruleType 取 "suffix"（域名后缀）/ "exact"（精确域名）。
// policy 取 "direct" / "proxy" / "target:<节点或策略组>"。
func (s *CoreService) SetSiteRuleWithType(domain, ruleType, policy string) error {
	d, err := normalizeSiteDomain(domain)
	if err != nil {
		return err
	}
	rt, err := normalizeSiteRuleType(ruleType)
	if err != nil {
		return err
	}
	policy, err = s.normalizeSitePolicy(policy)
	if err != nil {
		return err
	}

	// 规则读-改-写必须整段串行：并发修改不能基于同一底稿互相覆盖。
	s.rulesMu.Lock()
	s.mu.RLock()
	next := append([]SiteRule(nil), s.siteRules...)
	s.mu.RUnlock()
	found := false
	for i := range next {
		if next[i].Type == rt && strings.EqualFold(next[i].Domain, d) {
			next[i].Policy = policy
			found = true
			break
		}
	}
	if !found {
		next = append(next, SiteRule{Domain: d, Type: rt, Policy: policy})
	}

	if err := s.persistSiteRules(next); err != nil {
		s.rulesMu.Unlock()
		return fmt.Errorf("保存网站规则失败: %w", err)
	}
	s.mu.Lock()
	s.siteRules = next
	s.mu.Unlock()
	s.rulesMu.Unlock()

	if err := s.applyGeneratedConfig(); err != nil {
		return err
	}
	s.closeSiteConnections(d, rt)
	return nil
}

// DeleteSiteRule 删除该域名的全部规则（精确与后缀）。
func (s *CoreService) DeleteSiteRule(domain string) error {
	return s.deleteSiteRule(domain, "")
}

// DeleteSiteRuleWithType 只删除指定匹配类型的规则。
func (s *CoreService) DeleteSiteRuleWithType(domain, ruleType string) error {
	rt, err := normalizeSiteRuleType(ruleType)
	if err != nil {
		return err
	}
	return s.deleteSiteRule(domain, rt)
}

func (s *CoreService) deleteSiteRule(domain, onlyType string) error {
	d, err := normalizeSiteDomain(domain)
	if err != nil {
		return err
	}
	// 规则读-改-写必须整段串行：并发修改不能基于同一底稿互相覆盖。
	s.rulesMu.Lock()
	s.mu.RLock()
	next := make([]SiteRule, 0, len(s.siteRules))
	var removed []SiteRule
	for _, r := range s.siteRules {
		match := strings.EqualFold(r.Domain, d) && (onlyType == "" || r.Type == onlyType)
		if match {
			removed = append(removed, r)
			continue
		}
		next = append(next, r)
	}
	s.mu.RUnlock()

	if err := s.persistSiteRules(next); err != nil {
		s.rulesMu.Unlock()
		return fmt.Errorf("保存网站规则失败: %w", err)
	}
	s.mu.Lock()
	s.siteRules = next
	s.mu.Unlock()
	s.rulesMu.Unlock()

	if err := s.applyGeneratedConfig(); err != nil {
		return err
	}
	for _, r := range removed {
		s.closeSiteConnections(r.Domain, r.Type)
	}
	return nil
}

func (s *CoreService) normalizeSitePolicy(policy string) (string, error) {
	policy = strings.TrimSpace(policy)
	switch {
	case policy == "direct":
		return "direct", nil
	case policy == "proxy":
		s.mu.RLock()
		group := configgen.MainProxyGroup(s.subConfig)
		s.mu.RUnlock()
		if group == "" {
			return "", fmt.Errorf("还没有可用节点，请先添加订阅")
		}
		return "proxy", nil
	case strings.HasPrefix(policy, processTargetPrefix):
		target := strings.TrimSpace(strings.TrimPrefix(policy, processTargetPrefix))
		if strings.ContainsAny(target, ",\n\r\t\x00") {
			return "", fmt.Errorf("节点名含有非法字符")
		}
		if err := s.validateProcessTarget(target); err != nil {
			return "", err
		}
		return processTargetPrefix + target, nil
	default:
		return "", fmt.Errorf("不支持的网站出口: %s", policy)
	}
}

// applyGeneratedConfig 重新生成并热加载配置，让网站/智能分流修改即时生效。
func (s *CoreService) applyGeneratedConfig() error {
	if s.api == nil || s.mgr == nil || !s.mgr.IsRunning() {
		return nil
	}
	confPath, err := configgen.Write(dataDir(), s.options())
	if err != nil {
		return fmt.Errorf("生成配置失败: %w", err)
	}
	if err := s.reloadConfig(confPath); err != nil {
		s.dbg("reload site rules failed, fallback to kernel restart: %v", err)
		if restartErr := s.RestartKernel(); restartErr != nil {
			return fmt.Errorf("规则已保存，但重载内核失败: %v（重启也失败: %w）", err, restartErr)
		}
	}
	s.selectProcessTargets()
	s.invalidateConnCache()
	return nil
}

// closeSiteConnections 断开命中该网站的旧连接，让新规则立刻生效。
// 精确规则只断该主机；后缀规则同时断子域名。
// mihomo 只在建连时匹配规则，不主动断开的话用户会以为没生效。
func (s *CoreService) closeSiteConnections(domain, ruleType string) {
	if s.api == nil || domain == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	resp, err := s.api.Connections(ctx)
	if err != nil {
		return
	}
	for _, c := range resp.Connections {
		host := strings.ToLower(strings.TrimSuffix(c.Metadata.Host, "."))
		if host == "" {
			host = strings.ToLower(c.Metadata.DestinationIP)
		}
		match := host == domain
		if ruleType != siteRuleExact {
			match = match || strings.HasSuffix(host, "."+domain)
		}
		if match {
			_ = s.api.CloseConnection(ctx, c.ID)
		}
	}
	s.invalidateConnCache()
}

// ProcessRules 返回当前的进程分流表。
func (s *CoreService) ProcessRules() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]string, len(s.procRules))
	for k, v := range s.procRules {
		out[k] = v
	}
	return out
}

// SetProcessRule 设置某个程序的分流策略。
// policy 取 "proxy" / "direct" / "follow"，或 "target:<节点/策略组名>"。
// follow 表示删除该记录、回到订阅规则。
//
// 返回值是"补断开的旧连接条数"。mihomo 只在建连那一刻匹配规则，已建立的
// 连接不会重新判定，所以改完策略必须把该进程的老连接掐掉，用户才能立刻看到效果。
func (s *CoreService) SetProcessRule(proc, policy string) (int, error) {
	ident, ok := procid.ParseKey(proc)
	if !ok {
		return 0, fmt.Errorf("进程身份无效：需要完整的可执行文件路径或 EXE 名")
	}
	if ident.Kind == procid.KindName {
		// 名称身份无法区分同名程序，属于明确降级；必须留痕。
		s.logIdentityFallback(ident.Key, ident.DegradeReason)
	}

	target := ""
	switch {
	case policy == "proxy" || policy == "direct":
	case policy == "follow" || policy == "":
		policy = "follow"
	case strings.HasPrefix(policy, processTargetPrefix):
		target = strings.TrimSpace(strings.TrimPrefix(policy, processTargetPrefix))
		if err := s.validateProcessTarget(target); err != nil {
			return 0, err
		}
		policy = processTargetPrefix + target
	default:
		return 0, fmt.Errorf("不支持的策略: %s", policy)
	}

	if policy == "proxy" {
		s.mu.RLock()
		group := configgen.MainProxyGroup(s.subConfig)
		s.mu.RUnlock()
		if group == "" {
			return 0, fmt.Errorf("还没有可用节点，请先添加订阅")
		}
	}

	// 规则读-改-写必须整段串行：并发修改不能基于同一底稿互相覆盖。
	s.rulesMu.Lock()
	// 查旧值时忽略键的大小写差异；路径身份在 Windows 上不区分大小写。
	s.mu.RLock()
	oldKey := ident.Key
	oldPolicy := s.procRules[ident.Key]
	for k, v := range s.procRules {
		if strings.EqualFold(k, ident.Key) {
			oldKey, oldPolicy = k, v
			break
		}
	}
	s.mu.RUnlock()
	if oldKey == ident.Key && oldPolicy == policy {
		s.rulesMu.Unlock()
		return 0, nil
	}

	// 先在副本上完成修改并落盘，成功后才替换内存中的规则表。
	// 写文件失败时内存保持旧值，界面回滚后不会出现"显示已改但重启丢失"。
	s.mu.RLock()
	next := make(map[string]string, len(s.procRules)+1)
	for k, v := range s.procRules {
		if !strings.EqualFold(k, ident.Key) {
			next[k] = v
		}
	}
	s.mu.RUnlock()
	if policy != "follow" {
		next[ident.Key] = policy
	}

	if err := s.persistProcRuleSnapshot(next); err != nil {
		s.rulesMu.Unlock()
		return 0, fmt.Errorf("保存进程规则失败: %w", err)
	}
	s.mu.Lock()
	s.procRules = next
	s.mu.Unlock()
	s.rulesMu.Unlock()

	if s.api == nil || s.mgr == nil || !s.mgr.IsRunning() {
		return 0, nil
	}

	// 只要变更涉及"指定节点"，就必须改 proxy-groups / rules，
	// 通过配置重载生效；纯 direct/proxy 仍走 provider 热刷新。
	targetInvolved := strings.HasPrefix(oldPolicy, processTargetPrefix) ||
		strings.HasPrefix(policy, processTargetPrefix)
	if targetInvolved {
		confPath, err := configgen.Write(dataDir(), s.options())
		if err != nil {
			return 0, fmt.Errorf("规则已保存，但生成配置失败: %w", err)
		}
		if err := s.reloadConfig(confPath); err != nil {
			s.dbg("reload config failed, fallback to kernel restart: %v", err)
			if restartErr := s.RestartKernel(); restartErr != nil {
				return 0, fmt.Errorf("规则已保存，但重载内核失败: %v（重启也失败: %w）", err, restartErr)
			}
		}
		s.selectProcessTargets()
		return s.closeProcessConnections(ident), nil
	}

	// 热刷新：只重新加载这两个 rule-provider，不重载整个配置，
	// 已经建立的连接一条都不会断。
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for _, name := range []string{procDirectProv, procProxyProv} {
		if err := s.api.UpdateRuleProvider(ctx, name); err != nil {
			return 0, fmt.Errorf("规则已保存，但热刷新失败（重启内核可生效）: %w", err)
		}
	}
	return s.closeProcessConnections(ident), nil
}

// validateProcessTarget 校验指定出口是否存在。
// 内核没运行时只能依据当前订阅解析结果判断。
func (s *CoreService) validateProcessTarget(target string) error {
	if target == "" {
		return fmt.Errorf("指定的节点名为空")
	}
	if strings.ContainsAny(target, "\n\r\t\x00") {
		return fmt.Errorf("节点名含有非法字符")
	}
	if strings.HasPrefix(target, configgen.ProcessGroupPrefix) {
		return fmt.Errorf("不能把进程指向内部隐藏策略组")
	}

	if s.api != nil && s.mgr != nil && s.mgr.IsRunning() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		proxies, _, err := s.allProxies(ctx)
		if err != nil {
			return fmt.Errorf("读取节点列表失败: %w", err)
		}
		if _, ok := proxies[target]; !ok {
			return fmt.Errorf("找不到节点或策略组: %s", target)
		}
		return nil
	}

	s.mu.RLock()
	explicit := s.subTargets[target]
	hasProvider := len(s.subProviders) > 0
	s.mu.RUnlock()
	if !explicit && !hasProvider {
		return fmt.Errorf("找不到节点或策略组: %s", target)
	}
	return nil
}

// closeProcessConnections 掐掉某个进程的旧连接，让新规则立即生效。
func (s *CoreService) closeProcessConnections(target procid.Identity) int {
	if s.api == nil || !target.Valid() {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	closed := 0
	resp, err := s.api.Connections(ctx)
	if err != nil {
		return 0
	}
	for _, c := range resp.Connections {
		ident := s.identifyConnection(c.Metadata.Process, c.Metadata.ProcessPath)
		if !identityMatches(target, ident) {
			continue
		}
		if err := s.api.CloseConnection(ctx, c.ID); err == nil {
			closed++
		}
	}
	s.invalidateConnCache()
	return closed
}

// identityMatches 判断连接身份是否命中目标规则。
//
// 路径规则只命中同一路径；名称规则（降级）按 EXE 名命中所有同名进程，
// 与实际 PROCESS-NAME 规则的影响范围保持一致。
func identityMatches(target, conn procid.Identity) bool {
	if !target.Valid() || !conn.Valid() {
		return false
	}
	if target.Equal(conn) {
		return true
	}
	if target.Kind == procid.KindName {
		return strings.EqualFold(target.Name, conn.Name)
	}
	return false
}
