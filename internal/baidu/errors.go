package baidu

import (
	"errors"
	"fmt"
	"strings"
)

// 百度网盘开放平台 errno 常量。
// 完整表见 https://pan.baidu.com/union/doc/平台简介/错误码/
//
// 注意：百度接口的业务错误码在 HTTP 200 的响应体里，不在 HTTP 状态码上。
const (
	ErrnoOK = 0

	// --- 通用 / 参数 ---
	// ErrnoGeneric 是网页版接口最常见的偶发错误码。
	//
	// 实测（2026-11-21）：同一个目录的相同请求，第一次返回 errno=1，
	// 几秒后重试即正常返回 errno=0 + 完整数据。属于服务端抖动或频控，
	// 必须按可重试处理 —— 否则一次偶发失败会让整个目录扫描中止，
	// 进而丢掉该目录下的全部文件。
	ErrnoGeneric = 1
	// ErrnoPartialFailed 批量处理部分失败。取 dlink 时偶发，重试通常可恢复。
	ErrnoPartialFailed = 12
	ErrnoParamInvalid  = 2     // 参数错误
	ErrnoUnsupported   = 3     // 不支持此接口
	ErrnoFileNotExist  = -9    // 文件或目录不存在
	ErrnoPathInvalid   = -3    // 文件名不存在
	ErrnoNoPermission  = -7    // 文件或目录名错误，或无权访问
	ErrnoParamInvalid2 = 31023 // 参数错误
	ErrnoFileNotFound  = 31066 // 文件不存在

	// --- 身份验证 / 令牌 ---
	ErrnoAuthFailed   = -6    // 身份验证失败（token 失效的典型返回值）
	ErrnoTokenExpired = 20016 // access_token 已过期
	ErrnoTokenRevoked = 20017 // access_token 无效（用户解绑/撤销授权，刷新无用）
	ErrnoTokenInvalid = 31045 // access_token 验证未通过
	// OAuth 网关层错误码（与上面的 xpan 错误码不同一套）
	ErrnoOAuthTokenInvalid = 110 // token 不合法
	ErrnoOAuthTokenExpired = 111 // token 已过期

	// --- 应用审核 / 权限配额 ---
	ErrnoAppNotApproved  = 20011 // 应用审核中，仅前 10 个授权用户可用；或路径不在允许范围
	ErrnoCallLimit       = 20012 // 访问超限，调用次数达上限，触发限流
	ErrnoNoAPIPermission = 20013 // 权限不足，当前应用无接口权限
	ErrnoPathNotAllowed  = 20020 // 路径不在允许的访问范围内
	ErrnoQPSLimit        = 4     // 该 APP 访问该接口的 QPS 达上限
	ErrnoDailyQuota      = 17    // 每日访问限额
	ErrnoQPSQuota        = 18    // QPS 限额
	ErrnoTotalQuota      = 19    // 总量限额
	ErrnoNoInterfacePerm = 6     // 无接口权限

	// --- 频率控制 ---
	ErrnoRateLimited = 31034 // 命中接口频控（listall 建议 ≤8~10 次/分钟）

	// --- 下载链路 ---
	ErrnoAntiLeech       = 31326 // 命中防盗链（User-Agent 必须是 pan.baidu.com）
	ErrnoDLinkExpired    = 31360 // 下载链接过期，需重新获取 dlink
	ErrnoDLinkBadSign    = 31362 // 签名错误，下载链接不完整（不要截断/改写 dlink）
	ErrnoAccountRiskCtrl = 9013  // hit black uid file，账号触发风控

	// --- 上传限制（本项目只读，但错误码一并收录便于诊断）---
	ErrnoUploadTooLarge = 31365 // 文件总大小超限：普通 4GB / 会员 10GB / 超会 20GB

	// --- 共享目录 ---
	ErrnoShareAuthFailed = 42213 // 共享目录鉴权失败
	ErrnoShareMetaFailed = 42214 // 获取文件详情失败
	ErrnoUserNameFailed  = 42905 // 查询用户名失败（可重试）
)

// APIError 表示百度接口返回的业务错误（HTTP 200 但 errno != 0）。
type APIError struct {
	Errno     int
	Method    string
	RequestID string
	ErrMsg    string
	// Raw 是原始响应体片段，便于排查文档未覆盖的错误码。
	Raw string
}

func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "百度网盘接口错误: errno=%d", e.Errno)
	if e.Method != "" {
		fmt.Fprintf(&b, " method=%s", e.Method)
	}
	if desc, ok := errnoDesc[e.Errno]; ok {
		fmt.Fprintf(&b, "（%s）", desc)
	}
	if e.ErrMsg != "" {
		fmt.Fprintf(&b, " errmsg=%s", e.ErrMsg)
	}
	if e.RequestID != "" && e.RequestID != "0" {
		fmt.Fprintf(&b, " request_id=%s", e.RequestID)
	}
	if hint, ok := errnoHint[e.Errno]; ok {
		fmt.Fprintf(&b, "\n  → 处置建议: %s", hint)
	}
	return b.String()
}

// IsTokenExpired 表示 access_token 失效，刷新后可能恢复。
//
// 注意 20017（用户主动撤销授权）刷新也没用，必须重新授权，
// 因此它被单独排除。
func (e *APIError) IsTokenExpired() bool {
	switch e.Errno {
	case ErrnoAuthFailed, ErrnoTokenExpired, ErrnoTokenInvalid,
		ErrnoOAuthTokenInvalid, ErrnoOAuthTokenExpired:
		return true
	}
	return false
}

// IsTokenRevoked 表示令牌被撤销，只能重新走授权流程。
func (e *APIError) IsTokenRevoked() bool {
	return e.Errno == ErrnoTokenRevoked
}

// IsRateLimited 表示被限流或服务端偶发失败，应当退避后重试。
func (e *APIError) IsRateLimited() bool {
	switch e.Errno {
	case ErrnoGeneric, ErrnoPartialFailed, ErrnoRateLimited, ErrnoCallLimit,
		ErrnoQPSLimit, ErrnoQPSQuota, ErrnoDailyQuota, ErrnoTotalQuota:
		return true
	}
	return false
}

// IsNotFound 表示目标路径/文件不存在，重试没有意义。
//
// 注意 20020（路径不在允许范围内）**不属于**这一类：它是权限/作用域问题，
// 归到 IsPermissionDenied，否则会误导用户去检查文件是否存在。
func (e *APIError) IsNotFound() bool {
	switch e.Errno {
	case ErrnoFileNotExist, ErrnoPathInvalid, ErrnoFileNotFound:
		return true
	}
	return false
}

// IsPermissionDenied 表示权限不足或路径超出应用可访问范围。
func (e *APIError) IsPermissionDenied() bool {
	switch e.Errno {
	case ErrnoNoPermission, ErrnoNoAPIPermission, ErrnoNoInterfacePerm,
		ErrnoAppNotApproved, ErrnoPathNotAllowed:
		return true
	}
	return false
}

// IsDLinkStale 表示下载链接需要重新获取。
func (e *APIError) IsDLinkStale() bool {
	return e.Errno == ErrnoDLinkExpired
}

// IsRetryable 汇总判断：限流与令牌过期可重试，其余不重试。
func (e *APIError) IsRetryable() bool {
	return e.IsRateLimited() || e.IsTokenExpired()
}

var errnoDesc = map[int]string{
	ErrnoParamInvalid:      "参数错误",
	ErrnoUnsupported:       "不支持此接口",
	ErrnoFileNotExist:      "文件或目录不存在",
	ErrnoPathInvalid:       "文件名不存在",
	ErrnoNoPermission:      "文件或目录名错误，或无权访问",
	ErrnoParamInvalid2:     "参数错误",
	ErrnoFileNotFound:      "文件不存在",
	ErrnoAuthFailed:        "身份验证失败",
	ErrnoTokenExpired:      "access_token 已过期",
	ErrnoTokenRevoked:      "access_token 无效（用户已解绑或撤销授权）",
	ErrnoTokenInvalid:      "access_token 验证未通过",
	ErrnoOAuthTokenInvalid: "token 不合法",
	ErrnoOAuthTokenExpired: "token 已过期",
	ErrnoAppNotApproved:    "应用未通过上线审核（仅前 10 个授权用户可用），或路径不在允许范围内",
	ErrnoCallLimit:         "访问超限，调用次数已达上限，触发限流",
	ErrnoNoAPIPermission:   "权限不足，当前应用无该接口权限",
	ErrnoPathNotAllowed:    "路径不在允许的访问范围内",
	ErrnoQPSLimit:          "该应用访问此接口的 QPS 达到上限",
	ErrnoDailyQuota:        "每日访问限额",
	ErrnoQPSQuota:          "QPS 限额",
	ErrnoTotalQuota:        "总量限额",
	ErrnoNoInterfacePerm:   "无接口权限",
	ErrnoGeneric:           "偶发错误（重试通常可恢复）",
	ErrnoPartialFailed:     "批量处理部分失败（重试通常可恢复）",
	ErrnoRateLimited:       "命中接口频控",
	ErrnoAntiLeech:         "命中防盗链（User-Agent 校验未通过）",
	ErrnoDLinkExpired:      "下载链接已过期",
	ErrnoDLinkBadSign:      "签名错误，下载链接不完整",
	ErrnoAccountRiskCtrl:   "账号触发风控（hit black uid file）",
	ErrnoUploadTooLarge:    "文件总大小超限",
	ErrnoShareAuthFailed:   "共享目录鉴权失败",
	ErrnoShareMetaFailed:   "获取文件详情失败",
	ErrnoUserNameFailed:    "查询用户名失败",
}

// 未过审应用最重要的两个坑，单独给出可操作的提示。
const hintAppScope = "开放平台应用默认只能访问 /apps/<应用名>/ 目录（用户侧显示为 /我的应用数据/<应用名>/）；" +
	"把要转存的文件先放到该目录下，或完成应用上线审核申请更大范围权限"
const hintAppQuota = "未通过上线审核的应用接口频率被限制为 10 次/小时、最多 10 个授权用户；" +
	"请在 https://pan.baidu.com/union/console/applist 提交应用上线审核"

var errnoHint = map[int]string{
	ErrnoTokenExpired:      "程序会自动刷新；若持续失败请重新执行 baidu-oss auth login",
	ErrnoTokenInvalid:      "程序会自动刷新；若持续失败请重新执行 baidu-oss auth login",
	ErrnoAuthFailed:        "用 baidu-oss auth status 检查令牌；必要时重新 baidu-oss auth login",
	ErrnoOAuthTokenExpired: "程序会自动刷新；若持续失败请重新执行 baidu-oss auth login",
	ErrnoTokenRevoked:      "用户已撤销授权，刷新无效，必须重新执行 baidu-oss auth login",
	ErrnoNoPermission:      hintAppScope,
	ErrnoPathNotAllowed:    hintAppScope,
	ErrnoAppNotApproved:    hintAppQuota + "；" + hintAppScope,
	ErrnoCallLimit:         hintAppQuota,
	ErrnoNoAPIPermission:   "在应用管理页确认已申请并开通 netdisk 相关接口权限",
	ErrnoNoInterfacePerm:   "在应用管理页确认已申请并开通 netdisk 相关接口权限",
	ErrnoFileNotExist:      "用 baidu-oss ls 确认路径；注意中文路径与大小写",
	ErrnoPathInvalid:       "用 baidu-oss ls 确认路径；注意中文路径与大小写",
	ErrnoFileNotFound:      "用 baidu-oss ls 确认路径",
	ErrnoRateLimited:       "降低 transfer.concurrency，或调低 baidu.qps（listall 建议 ≤8 次/分钟）",
	ErrnoQPSLimit:          "降低 transfer.concurrency，或调低 baidu.qps",
	ErrnoAntiLeech:         "确认 baidu.user_agent 为 pan.baidu.com（默认即是）",
	ErrnoDLinkExpired:      "程序会自动重新获取 dlink；dlink 有效期为 8 小时",
	ErrnoDLinkBadSign:      "不要手工截断或改写 dlink 查询串；确认 baidu.append_token_to_dlink=true",
	ErrnoAccountRiskCtrl:   "账号被百度风控，请降低频率或改用其它账号；必要时联系百度客服",
	ErrnoParamInvalid:      "检查 dir/path/fsids 参数格式，fsids 需为 JSON 数组字符串且不超过 100 个",
	ErrnoParamInvalid2:     "检查 dir/path/fsids 参数格式",
	ErrnoShareMetaFailed:   "确认 fs_id 存在且当前账号有访问权限",
}

// ErrNoDLink 表示接口没有返回可用的下载地址。
var ErrNoDLink = errors.New("百度接口未返回 dlink（下载链接）")

// ErrEmptyList 表示目录为空或路径下没有文件。
var ErrEmptyList = errors.New("目录为空")
