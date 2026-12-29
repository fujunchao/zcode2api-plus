// 伪装客户端档案：官方 ZCode 客户端的请求格式是**一个三元组的纯函数**。
//
// 官方 3.14.3 的 detectEnvInfo 只从三项取值：
//
//	platform  = process.platform          → win32（裸平台名，不带架构）
//	arch      = process.arch              → x64
//	osRelease = os.release()              → 10.0.26100
//
// 请求头与 body 里 # Environment 段的平台信息全部由它派生：
//
//	X-Platform        = platform-arch                     → win32-x64
//	X-Os-Category     = darwin→macos / win32→windows / 其余 linux
//	X-Os-Version      = osRelease                         → 10.0.26100
//	env Platform      = platform                          → win32
//	env OS Version    = `${platform} ${osRelease} ${arch}` → win32 10.0.26100 x64
//
// 所以官方客户端**结构上不可能**出现「请求头说 Windows、body 说 Linux」这类矛盾。
// 本文件是上述派生关系的唯一实现处；其它包只许调用 ZcodeClientProfile()，
// 不许再写平台 / 架构 / 内核串 / 语言 / 时区字面量——否则同一个账号会向上游
// 同时声称两个身份，而这正是上游可以交叉比对的破绽。静态守卫见
// profile_literals_test.go。
//
// 特别注意**两种平台串形态不可混用**（官方本身就是两种）：
//
//	请求头 X-Platform  = `${platform}-${arch}`      → win32-x64
//	查询参数 platform= = win32→windows、x64→x86_64  → windows-x86_64
//
// 历史上这两处共用一个常量，是「一个值两种格式」的潜在错误来源。
//
// 背景与完整规格见 docs/plan-client-format-parity.md。
package config

import "strings"

// 伪装档案的可配置项。默认值刻意**不跟随运行环境**：网关多跑在 Linux 容器里，
// 而伪装身份声称桌面客户端，跟随环境会让请求头与 body 自相矛盾。环境变量名
// 保持向后兼容（旧部署只设过 ZCODE_CLIENT_PLATFORM 时行为不变，见 config.go）。
var (
	// ZcodeClientBarePlatform 官方 process.platform 形态（裸平台名，不带架构）。
	ZcodeClientBarePlatform = env("ZCODE_CLIENT_BARE_PLATFORM", "win32")
	// ZcodeClientArch 官方 process.arch 形态。
	ZcodeClientArch = env("ZCODE_CLIENT_ARCH", "x64")
	// ZcodeClientShell 官方 basename($SHELL ?? $ComSpec)；Windows 下即 cmd.exe。
	ZcodeClientShell = env("ZCODE_CLIENT_SHELL", "cmd.exe")
	// ZcodeClientCWD # Environment 段里的工作目录。真实客户端报用户真实工程目录，
	// 这里是伪装值：取一个与桌面身份自洽、且不含任何本机信息的绝对路径即可。
	ZcodeClientCWD = env("ZCODE_CLIENT_CWD", `C:\projects\demo`)
	// ZcodeClientSourceTitle 官方 X-Title 的后半段：cli（命令行）或 electron（桌面端）。
	ZcodeClientSourceTitle = env("ZCODE_CLIENT_SOURCE_TITLE", "electron")
	// ZcodeClientReleaseChannel 官方 X-Release-Channel；生产环境恒为 production
	// （客户端按 ZCODE_ENV 判定：非 test 即 production）。
	ZcodeClientReleaseChannel = env("ZCODE_CLIENT_RELEASE_CHANNEL", "production")
	// ZcodeClientAISDKVersion 官方模型请求 User-Agent 里的 ai-sdk/provider-utils 版本。
	// 2026-09-24 由 golden 抓包实测（见 docs/analysis-client-golden-diff-20260924.md）。
	ZcodeClientAISDKVersion = env("ZCODE_CLIENT_AISDK_VERSION", "4.0.27")
	// ZcodeClientNodeMajor 官方模型请求 User-Agent 里的 runtime/node.js 主版本。
	// 2026-10-10 核实 ZCode 3.14.5 随包 Node v24.14.0，navigator UA 为 Node.js/24。
	// 这里只维护兼容声明，不改变网关的 Go 运行时；显式环境覆盖仍然优先。
	ZcodeClientNodeMajor = env("ZCODE_CLIENT_NODE_MAJOR", "24")
)

// ZcodeProfile 伪装身份的运行时快照。
type ZcodeProfile struct {
	BarePlatform   string // win32
	Arch           string // x64
	OSRelease      string // 10.0.26100
	Shell          string // cmd.exe
	CWD            string // 伪装工作目录
	AppVersion     string // 4.2.1（默认，复用 3191 档案）；回退 4.2.0 / 4.1.2 / 4.0.0 / 3.19.1 / 3.18.x / 3.17.x / 3.16.3 走环境变量
	SourceTitle    string // electron | cli
	ReleaseChannel string // production
	Language       string // zh-CN
	Timezone       string // Asia/Shanghai
	AISDKVersion   string // 4.0.27
	NodeMajor      string // 24
}

// ZcodeClientProfile 按当前配置组装档案。
//
// 刻意每次读包级变量、不做 sync.Once 缓存：后台「系統設定」与测试夹具都会改这些
// 变量，缓存会让改动静默不生效（此类 bug 表现为「改了配置但请求没变」，
// 排查成本远高于这里的几次字符串读取）。
func ZcodeClientProfile() ZcodeProfile {
	return ZcodeProfile{
		BarePlatform:   ZcodeClientBarePlatform,
		Arch:           ZcodeClientArch,
		OSRelease:      ZcodeClientOSVersion,
		Shell:          ZcodeClientShell,
		CWD:            ZcodeClientCWD,
		AppVersion:     ZcodeClientVersion,
		SourceTitle:    ZcodeClientSourceTitle,
		ReleaseChannel: ZcodeClientReleaseChannel,
		Language:       ZcodeClientLanguage,
		Timezone:       ZcodeClientTimezone,
		AISDKVersion:   ZcodeClientAISDKVersion,
		NodeMajor:      ZcodeClientNodeMajor,
	}
}

// ZcodeClientQueryPlatform 将配置的复合平台串转换成客户端配置接口的查询格式。
// 保留 ZCODE_CLIENT_PLATFORM 的历史覆盖入口，只复用已有的平台/架构别名映射；
// 已规范化或自定义的值不需要再另设一份配置。
func ZcodeClientQueryPlatform() string {
	bare, arch, _ := strings.Cut(ZcodeClientPlatform, "-")
	return (ZcodeProfile{BarePlatform: bare, Arch: arch}).QueryPlatform()
}

// ZcodeQueryPlatform 查询参数 `platform=` 的最终取值——**所有查询点都必须走它**。
//
// 正常路径 = ZcodeClientQueryPlatform()（官方格式，如 windows-x86_64）；
// ZCODE_QUERY_PLATFORM 非空时整体覆盖，供格式变脸时免重编回退。
//
// 覆盖位只作用于查询参数，**不碰请求头 X-Platform**：官方这两处本身就是两种
// 格式，用一个开关同时改两处只会制造新的头体矛盾。
func ZcodeQueryPlatform() string {
	if v := strings.TrimSpace(ZcodeQueryPlatformOverride); v != "" {
		return v
	}
	return ZcodeClientQueryPlatform()
}

// Platform 请求头 X-Platform 的取值：`${platform}-${arch}`，如 win32-x64。
// 架构为空时退化为裸平台名，不产出带尾连字符的畸形值。
func (p ZcodeProfile) Platform() string {
	if p.Arch == "" {
		return p.BarePlatform
	}
	return p.BarePlatform + "-" + p.Arch
}

// OSCategory 请求头 X-Os-Category 的取值：darwin→macos / win32→windows / 其余 linux。
func (p ZcodeProfile) OSCategory() string {
	switch p.BarePlatform {
	case "darwin":
		return "macos"
	case "win32":
		return "windows"
	default:
		return "linux"
	}
}

// QueryPlatform 查询参数 platform= 的取值。**与 Platform() 不是同一格式**：
// 官方把 win32 写成 windows、x64 写成 x86_64、arm64 写成 aarch64。
func (p ZcodeProfile) QueryPlatform() string {
	plat := p.BarePlatform
	if plat == "win32" {
		plat = "windows"
	}
	arch := p.Arch
	switch arch {
	case "x64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}
	if arch == "" {
		return plat
	}
	return plat + "-" + arch
}

// EnvPlatform # Environment 段的 Platform 行：裸平台名，不是复合形态。
// 官方此处填 process.platform（win32），填成 win32-x64 就是伪造痕迹。
func (p ZcodeProfile) EnvPlatform() string { return p.BarePlatform }

// EnvOSVersion # Environment 段的 OS Version 行：`${platform} ${release} ${arch}`。
func (p ZcodeProfile) EnvOSVersion() string {
	return strings.Join([]string{p.BarePlatform, p.OSRelease, p.Arch}, " ")
}

// Title 请求头 X-Title 的取值：`Z Code@${sourceTitle}`。
func (p ZcodeProfile) Title() string { return "Z Code@" + p.SourceTitle }

// ModelUserAgent 模型请求的 User-Agent。
//
// 与 `UserAgent`（裸 `ZCode/<版本>`）不同：模型请求由 ai-sdk 发出，UA 是 ai-sdk 拼的，
// SDK 拼接形态跨版本不变（3.16.3 / 3.17.x / 3.18.x / 3.19.x / 4.0.0 / 4.1.2 / 4.2.0 / 4.2.1 / 4.2.3 相同）；
// 4.2.3 沿用已核验的 SDK 版本字面量与运行时 4.0.27 / node 24，当前默认版本为 4.2.3：
//
//	ZCode/4.2.3 ai-sdk/provider-utils/4.0.27 runtime/node.js/24
//
// 而非模型接口（`/api/v1/agent/configs`、额度、领取）用的是裸串——所以这两处**必须分开**，
// 用一个常量两处用会留下「模型请求少了 ai-sdk 后缀」这个可被上游识别的差异。
func (p ZcodeProfile) ModelUserAgent() string {
	return "ZCode/" + p.AppVersion + " ai-sdk/provider-utils/" + p.AISDKVersion +
		" runtime/node.js/" + p.NodeMajor
}

// ZcodeSourceHeaders 非模型端点（配置 / 额度 / 领取 / 遥测）的「来源头」集合。
//
// 官方客户端由 buildCliZCodeSourceHeaders 统一产出这批头，模型端点与非模型端点
// 各自携带——**集合相同，只有 User-Agent 的形态不同**：
//
//	模型端点   User-Agent = ZCode/<ver> ai-sdk/provider-utils/<v> runtime/node.js/<major>
//	非模型端点 User-Agent = ZCode/<ver>                            （裸串）
//
// 此前只有模型端点走 upstream/request.go 的固定头表，非模型端点（quota / claim）
// 只带了其中的版本与平台两项，另外六项（X-Title / X-Release-Channel /
// X-Client-Language / X-Client-Timezone / X-Os-Category / X-Os-Version）缺失。
// 缺头与多发头一样是可被指纹化的差异，这里收敛成一份。
//
// 返回**新 map**：调用方会往里补 Content-Type / X-Device-Mid / Authorization，
// 共享同一份 map 会让一个请求污染后续所有请求。
//
// 刻意**不含 X-ZCode-Agent**：该头（值 glm）只属于模型端点，官方在额度/领取
// 端点上不发它。
func ZcodeSourceHeaders() map[string]string {
	p := ZcodeClientProfile()
	return map[string]string{
		"User-Agent":          UserAgent,
		"HTTP-Referer":        ZcodeEndpointOrigin,
		"X-Title":             p.Title(),
		"X-Release-Channel":   p.ReleaseChannel,
		"X-Client-Language":   p.Language,
		"X-Client-Timezone":   p.Timezone,
		"X-Platform":          p.Platform(),
		"X-Os-Category":       p.OSCategory(),
		"X-Os-Version":        p.OSRelease,
		"X-ZCode-App-Version": p.AppVersion,
	}
}
