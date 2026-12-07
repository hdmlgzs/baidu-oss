package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hdmlgzs/baidu-oss/internal/baidu"
	"github.com/hdmlgzs/baidu-oss/internal/meta"
	"github.com/hdmlgzs/baidu-oss/internal/ossx"
	"github.com/hdmlgzs/baidu-oss/internal/transfer"
)

func newDoctorCmd() *cobra.Command {
	var deep bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "体检：逐项验证配置、凭证、网络与内网连通性",
		Long: `在真正开始几小时的传输任务之前，把所有配置问题一次性暴露出来。

检查项：
  1. 配置文件是否加载成功、关键字段是否齐备
  2. ECS 元数据探测结果（region / instance-id）
  3. OSS endpoint 内网/公网判定，以及是否真的连得通
  4. bucket 是否存在、凭证是否有权限
  5. 百度 AppKey/SecretKey 是否配置
  6. 令牌是否有效、账号会员类型（决定下载速度档位）
  7. 状态目录是否可写
  8. 内存预算是否合理

任何一项失败都会给出具体处置建议。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			r := &report{}
			r.section("1. 配置")
			r.ok("配置文件", a.cfg.Source)
			r.ok("配置目录", a.cfg.Dir)
			r.ok("状态目录", a.cfg.Transfer.StateDir)
			r.info("并发设置", fmt.Sprintf("文件 %d × 分片 %d，分片 %dMB",
				a.cfg.Transfer.Concurrency, a.cfg.Transfer.PartConcurrency, a.cfg.Transfer.PartSizeMB))
			budget := a.cfg.MemBudget()
			if budget > 2*1024*1024*1024 {
				r.warn("内存预算", fmt.Sprintf("%s —— 并发×分片偏大，小内存 ECS 可能 OOM，"+
					"建议调低 --part-concurrency 或 --part-size", transfer.HumanBytes(budget)))
			} else {
				r.ok("内存预算", transfer.HumanBytes(budget)+"（分片在内存中中转，不写磁盘）")
			}
			if err := stateWritable(a.cfg.Transfer.StateDir); err != nil {
				r.fail("状态目录可写", err.Error())
			} else {
				r.ok("状态目录可写", "是")
			}

			r.section("2. ECS 环境")
			info := meta.NewClient().Probe(ctx)
			if !info.Available {
				r.warn("ECS 元数据", "探测不到 —— 当前不在 ECS 上，或元数据服务被禁用。"+
					"此时无法使用 OSS 内网 endpoint，上传会走公网并计费")
			} else {
				r.ok("ECS 实例", fmt.Sprintf("%s region=%s zone=%s%s",
					valueOrDash(info.InstanceID), info.RegionID, info.ZoneID,
					map[bool]string{true: " (加固模式)", false: ""}[info.Hardened]))
			}

			r.section("3. 阿里云 OSS")
			if err := a.cfg.RequireOSS(); err != nil {
				r.fail("OSS 配置", err.Error())
			} else {
				dec := resolveAndReport(ctx, a, r)
				if dec != nil {
					oc, err := a.newOSSClient(ctx)
					if err != nil {
						r.fail("创建 OSS 客户端", err.Error())
					} else {
						if perr := pingBucket(ctx, oc); perr != nil {
							r.fail("bucket 连通性与权限", perr.Error())
							// 只在真的是网络/连通性问题时才提内网限制；
							// 权限问题扯内网只会把人带偏。
							switch {
							case ossx.IsPermissionError(perr):
								r.hint("这是权限问题而非网络问题。内网连通性已单独验证通过，无需调整 --network")
							case dec.Internal:
								r.hint("内网 endpoint 只能从**同 region 的 ECS 内部**访问。" +
									"在本地或其它 region 调试请加 --network public")
							}
						} else {
							r.ok("bucket 连通性与权限",
								fmt.Sprintf("%s 可访问（%s）", oc.BucketName, dec.Resolved))

							// 统计遗留的未完成分片上传 —— 这些东西在 OSS 里照常计费
							pending, perr := oc.ListPendingUploads(ctx, "")
							switch {
							case perr != nil:
								r.info("遗留分片上传", "查询失败（可能需要 oss:ListMultipartUploads 权限）: "+perr.Error())
							case len(pending) > 0:
								r.warn("遗留分片上传", fmt.Sprintf("bucket 里有 %d 个未完成的分片上传，"+
									"它们**照常占用存储并计费**。用 `baidu-oss resume list` 查看，"+
									"`baidu-oss resume clean` 清理", len(pending)))
							default:
								r.ok("遗留分片上传", "无")
							}
						}

						// 账号归属诊断：决定"加 RAM 策略"还是"加 Bucket Policy"
						doctorAccountOwnership(ctx, a, oc, r)

						if deep {
							r.section("3b. OSS 写入自检（--deep）")
							r.info("说明", "会真实写入并删除一个临时对象，验证分片上传全链路权限")
							start := time.Now()
							if serr := oc.SelfTest(ctx, "baidu-oss-selftest"); serr != nil {
								r.fail("分片上传往返", serr.Error())
							} else {
								r.ok("分片上传往返", fmt.Sprintf(
									"Initiate → UploadPart → Complete → Head → Delete 全部通过（%s）",
									time.Since(start).Round(time.Millisecond)))
							}
						}
					}
				}
			}

			r.section("4. 百度网盘")
			if a.cfg.IsBDUSS() {
				doctorBDUSS(ctx, a, r)
			} else {
				doctorOAuth(ctx, a, r)
			}

			r.section("5. 汇总")
			if deep {
				r.info("提示", "写入自检已在 bucket 中创建并删除一个临时对象")
			}
			r.summary()
			if r.fails > 0 {
				return fmt.Errorf("体检发现 %d 个阻断性问题，请按上述建议修复后重试", r.fails)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&deep, "deep", false,
		"额外做一次真实的 OSS 分片上传往返（写入并删除临时对象），验证写路径权限")
	return cmd
}

// resolveAndReport 打印 endpoint 决策，返回决策结果（失败返回 nil）。
func resolveAndReport(ctx context.Context, a *app, r *report) *ossx.EndpointDecision {
	oc, err := a.newOSSClient(ctx)
	if err != nil {
		r.fail("endpoint 解析", err.Error())
		return nil
	}
	d := oc.Decision
	if d.Internal {
		r.ok("endpoint", fmt.Sprintf("%s（内网，上传不计公网流量费）", d.Resolved))
	} else {
		r.warn("endpoint", fmt.Sprintf("%s（公网，上传会产生流量费）", d.Resolved))
	}
	r.info("判定依据", d.Reason)
	return &d
}

// pingBucket 在带超时的上下文里做一次 bucket 探活。
func pingBucket(ctx context.Context, oc *ossx.Client) error {
	pingCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return oc.Ping(pingCtx)
}

func stateWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	probe := filepath.Join(dir, ".write-probe")
	f, err := os.Create(probe)
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(probe)
}

func maskSecret(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 6 {
		return "***"
	}
	return s[:3] + "..." + s[len(s)-3:]
}

// ---------------------------------------------------------------------------
// 体检报告渲染
// ---------------------------------------------------------------------------

type report struct {
	fails  int
	warns  int
	oks    int
	legend []string
}

func (r *report) section(title string) {
	fmt.Fprintf(os.Stdout, "\n━━━ %s ━━━\n", title)
}

func (r *report) ok(label, detail string) {
	r.oks++
	fmt.Fprintf(os.Stdout, "  ✓ %s: %s\n", label, detail)
}

func (r *report) info(label, detail string) {
	fmt.Fprintf(os.Stdout, "  · %s: %s\n", label, detail)
}

func (r *report) warn(label, detail string) {
	r.warns++
	fmt.Fprintf(os.Stdout, "  ⚠ %s: %s\n", label, detail)
}

func (r *report) fail(label, detail string) {
	r.fails++
	fmt.Fprintf(os.Stdout, "  ✗ %s: %s\n", label, detail)
}

func (r *report) hint(text string) {
	fmt.Fprintf(os.Stdout, "      → %s\n", text)
}

func (r *report) summary() {
	fmt.Fprintf(os.Stdout, "\n通过 %d 项，警告 %d 项，失败 %d 项。\n", r.oks, r.warns, r.fails)
	if r.fails == 0 && r.warns == 0 {
		fmt.Fprintln(os.Stdout, "一切就绪，可以开始传输。")
		return
	}
	if r.fails == 0 {
		fmt.Fprintln(os.Stdout, "没有阻断性问题，但请留意上面的 ⚠ 警告项。")
	}
}

// doctorOAuth 体检官方开放平台（access_token）模式。
func doctorOAuth(ctx context.Context, a *app, r *report) {
	r.info("鉴权模式", "oauth —— 官方开放平台 access_token（合规、稳定）")

	if err := a.cfg.RequireBaidu(); err != nil {
		r.fail("应用凭证", err.Error())
		r.hint("到 https://pan.baidu.com/union/console/applist 创建应用，" +
			"把 AppKey/SecretKey 写进配置文件的 baidu.app_key / baidu.secret_key")
		return
	}
	r.ok("应用凭证", "AppKey="+maskSecret(a.cfg.Baidu.AppKey))
	r.info("API 方言", "开放平台 xpan（/rest/2.0/xpan/...）")
	r.info("授权作用域", a.cfg.Baidu.Scope)
	r.info("下载 User-Agent", a.cfg.Baidu.UserAgent+"（必须是这个值，否则命中防盗链 errno=31326）")
	r.info("dlink 拼接 token", fmt.Sprintf("%v（文档要求必须拼接，保持 true）",
		a.cfg.Baidu.AppendTokenToDLink))

	token, terr := a.loadToken()
	if terr != nil {
		r.fail("读取令牌", terr.Error())
		return
	}
	if token == nil || token.AccessToken == "" {
		r.fail("授权状态", "尚未授权")
		r.hint("执行 baidu-oss auth login")
		return
	}
	r.ok("本地令牌", fmt.Sprintf("有效期至 %s（剩余 %s），refresh_token: %v",
		token.ExpiresAt.Format("2006-01-02 15:04"),
		token.Remaining().Round(time.Hour), token.RefreshToken != ""))

	bd, berr := a.newBaiduClient(ctx, true)
	if berr != nil {
		r.fail("构造百度客户端", berr.Error())
		return
	}
	acct, aerr := bd.Account(ctx)
	if aerr != nil {
		r.fail("服务端令牌校验", aerr.Error())
		r.hint("errno=-6/20016/20017 都说明令牌失效，执行 baidu-oss auth login 重新授权")
		return
	}
	r.ok("服务端令牌校验", fmt.Sprintf("账号 %s / %s", valueOrDash(acct.Name), acct.VipDesc))
	reportSpeedExpectation(r, acct)

	// 应用可访问范围提醒 —— 这是 OAuth 模式最容易白忙一场的坑
	r.warn("可访问范围",
		"未通过上线审核的应用默认只能访问 /apps/<应用名>/ 目录"+
			"（网盘客户端里显示为「我的应用数据/<应用名>」），且接口频率被限制为 10 次/小时。"+
			"请先用 `baidu-oss ls /apps/` 确认能看到你的应用目录；"+
			"生产使用需在控制台提交应用上线审核")
}

// doctorBDUSS 体检浏览器 Cookie（BDUSS）模式。
func doctorBDUSS(ctx context.Context, a *app, r *report) {
	r.info("鉴权模式", "bduss —— 浏览器 Cookie（非官方通道）")
	r.warn("合规与风险",
		"该模式绕过官方开放平台，违反百度服务条款，存在风控与封号风险；"+
			"网页接口无文档无 SLA，百度调整后可能随时失效；"+
			"BDUSS 等同于账号密码，泄漏即账号被盗")

	ck, err := a.loadCookie()
	if err != nil {
		r.fail("读取 Cookie", err.Error())
		return
	}
	if ck == nil || ck.BDUSS == "" {
		r.fail("Cookie 状态", "尚未配置")
		r.hint("执行 baidu-oss auth login --mode bduss，或在配置里填 baidu.bduss")
		return
	}

	cred := baidu.NewBDUSSCredential(
		ck.BDUSS, ck.STOKEN, ck.PTOKEN, ck.ExtraCookies, a.cfg.Baidu.UserAgent)
	r.ok("Cookie 已配置", cred.Describe())
	if !ck.SavedAt.IsZero() {
		age := time.Since(ck.SavedAt)
		if age > 7*24*time.Hour {
			r.warn("Cookie 保存时间", fmt.Sprintf("已保存 %s，浏览器登录态变化会使其失效", age.Round(time.Hour)))
		} else {
			r.info("Cookie 保存时间", fmt.Sprintf("%s 前", age.Round(time.Minute)))
		}
	}
	if ck.STOKEN == "" {
		r.warn("STOKEN 缺失", "部分接口需要 STOKEN，若出现异常请一并从浏览器复制")
	}
	r.info("API 方言", "网页版 /api（无 listall 接口，递归遍历走逐层 BFS，请求次数较多）")
	r.info("下载 User-Agent", a.cfg.Baidu.UserAgent+
		"（Cookie 通道用客户端 UA；若下载报 31326 可换成完整 PC 客户端 UA 试试）")

	bd, berr := a.newBaiduClient(ctx, true)
	if berr != nil {
		r.fail("构造百度客户端", berr.Error())
		return
	}

	// 用 quota 探活：它是只读、无副作用、且 Cookie 失效时会立刻报错的接口
	if q, qerr := bd.Quota(ctx); qerr != nil {
		r.fail("Cookie 有效性", qerr.Error())
		r.hint("重新登录 pan.baidu.com 并复制新的 BDUSS，然后 baidu-oss auth login --mode bduss")
		return
	} else {
		r.ok("Cookie 有效性", fmt.Sprintf("容量 %s / %s",
			transfer.HumanBytes(q.Used), transfer.HumanBytes(q.Total)))
	}

	if acct, aerr := bd.Account(ctx); aerr != nil {
		r.warn("账号信息", "获取失败（不影响传输）: "+aerr.Error())
	} else {
		r.ok("账号信息", fmt.Sprintf("%s / %s", valueOrDash(acct.Name), acct.VipDesc))
		reportSpeedExpectation(r, acct)
	}

	// Cookie 模式的最大优势：不受 /apps/ 目录限制
	r.ok("可访问范围", "网页版接口不受 /apps/<应用名>/ 限制，可访问网盘全盘")
	r.warn("接口频率", "网页接口没有公开的频率配额，但请求过快会触发风控；建议保持 baidu.qps 较低值")
}

// reportSpeedExpectation 给出下载速度的预期管理提示。
func reportSpeedExpectation(r *report, acct *baidu.AccountInfo) {
	if acct == nil {
		return
	}
	if acct.IsSVIP() {
		r.ok("下载速度预期", "SVIP 账号，不受普通用户限速档位约束")
		return
	}
	desc := "当前账号非超级会员(SVIP)"
	if acct.VipType < 0 {
		desc = "未能确认会员类型"
	}
	r.warn("下载速度预期", desc+"。百度官方明确 API 下载速度与网盘客户端一致、"+
		"按账号身份限速；社区实测普通账号常在几十~几百 KB/s，"+
		"且多线程无法突破（限速按账号而非按连接）。搬运大文件耗时以小时计")
}

// doctorAccountOwnership 对比 AK 所属账号与 bucket 所属账号。
//
// 这一步很关键：权限不足时，同账号只要给 RAM 用户加策略即可；
// 跨账号则 RAM 策略完全无效，必须在**桶所属账号**上配置 Bucket Policy。
// 两者的修复动作差别很大，猜错会白折腾半天。
func doctorAccountOwnership(ctx context.Context, a *app, oc *ossx.Client, r *report) {
	var (
		bucketOwner string
		ownerErr    error
		caller      *ossx.CallerIdentity
		callerErr   error
	)

	done := make(chan struct{}, 2)
	go func() {
		bucketOwner, ownerErr = oc.BucketOwner(ctx)
		done <- struct{}{}
	}()
	go func() {
		caller, callerErr = ossx.CallerAccount(ctx,
			a.cfg.OSS.AccessKeyID, a.cfg.OSS.AccessKeySecret, a.cfg.OSS.SecurityToken)
		done <- struct{}{}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			i = 2
		}
	}

	if callerErr != nil {
		r.warn("AK 所属账号", "查询失败（STS GetCallerIdentity）: "+callerErr.Error())
	} else {
		r.ok("AK 所属账号", fmt.Sprintf("%s（%s，类型 %s）",
			caller.AccountID, valueOrDash(caller.Arn), caller.IdentityType))
	}

	if ownerErr != nil {
		// 拿不到 Owner ID 时，错误信息本身往往就是答案
		if hint := ossx.CrossAccountHint(ownerErr); hint != "" {
			r.fail("账号归属", "跨账号！"+hint)
			return
		}
		r.warn("Bucket 所属账号", "查询失败: "+ownerErr.Error())
		return
	}
	r.ok("Bucket 所属账号", bucketOwner)

	if callerErr != nil || bucketOwner == "" {
		return
	}
	if caller.AccountID == bucketOwner {
		r.ok("账号归属", "AK 与 bucket 属于同一账号 → 权限不足时只需给该 RAM 用户追加策略")
		return
	}
	r.fail("账号归属", fmt.Sprintf(
		"跨账号！AK 属于 %s，而 bucket 属于 %s。\n"+
			"      → 给 RAM 用户加策略**无效**。必须在 bucket 所属账号（%s）上配置 Bucket Policy，"+
			"授权 ARN %s 访问；或改用 bucket 所属账号下的 AccessKey",
		caller.AccountID, bucketOwner, bucketOwner, valueOrDash(caller.Arn)))
}
