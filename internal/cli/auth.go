package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hdmlgzs/baidu-oss/internal/baidu"
)

func newAuthCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "百度网盘 OAuth 授权管理",
	}
	cmd.AddCommand(
		newAuthLoginCmd(),
		newAuthStatusCmd(),
		newAuthRefreshCmd(),
		newAuthLogoutCmd(),
		newAuthURLCmd(),
	)
	return cmd
}

func newAuthLoginCmd() *cobra.Command {
	var (
		mode     string
		code     string
		redirect string
		timeout  time.Duration
		bduss    string
		stoken   string
	)

	cmd := &cobra.Command{
		Use:   "login",
		Short: "授权百度网盘账号",
		Long: `授权百度网盘账号并保存 access_token / refresh_token。

默认使用【设备码模式】，最适合无浏览器的 ECS：
程序打印一个网址和验证码，你在手机或任意有浏览器的设备上打开并确认，
程序这边轮询等待，完成后令牌自动落盘。

也可以用【授权码模式】：
  baidu-oss auth login --mode code
  # 在本地浏览器打开打印出的网址，授权后会跳到
  # http://openapi.baidu.com/oauth/2.0/login_success?code=XXXX
  # 把 code 粘贴回终端即可

非交互场景可以直接传入 code：
  baidu-oss auth login --mode code --code XXXXXXXX

令牌默认保存在 ~/.baidu-oss/token.json（权限 0600）。
access_token 有效期 30 天，程序会在过期时自动用 refresh_token 续期。

⚠️ refresh_token 只能使用一次，且刷新失败会导致旧值立即失效。
   程序已对刷新做了串行化 + 落盘，请勿在多台机器上共用同一份 token.json。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			if redirect != "" {
				a.cfg.Baidu.RedirectURI = redirect
			}

			// BDUSS 模式不需要 AppKey/SecretKey，提前分流
			if m := strings.ToLower(mode); m == "bduss" || m == "cookie" || m == "cookies" {
				return loginBDUSS(ctx, a, bduss, stoken)
			}

			if err := a.cfg.RequireBaidu(); err != nil {
				return err
			}
			oauther, err := a.newOAuther()
			if err != nil {
				return err
			}

			switch strings.ToLower(mode) {
			case "", "device", "device_code", "device-code":
				return loginDevice(ctx, a, oauther, timeout)
			case "code", "authorization_code", "authcode":
				return loginAuthCode(ctx, a, oauther, code)
			case "bduss", "cookie", "cookies":
				return loginBDUSS(ctx, a, bduss, stoken)
			default:
				return fmt.Errorf("未知的 --mode %q，可选 device、code 或 bduss", mode)
			}
		},
	}

	cmd.Flags().StringVar(&mode, "mode", "device",
		"授权模式: device(设备码，默认) | code(授权码) | bduss(浏览器 Cookie，非官方)")
	cmd.Flags().StringVar(&code, "code", "", "授权码模式下的 code（配合 --mode code 使用，便于非交互执行）")
	cmd.Flags().StringVar(&redirect, "redirect-uri", "", "覆盖 redirect_uri（默认取配置，通常为 oob）")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "等待用户完成授权的最长时间")
	cmd.Flags().StringVar(&bduss, "bduss", "", "BDUSS Cookie 值（配合 --mode bduss，非交互场景用）")
	cmd.Flags().StringVar(&stoken, "stoken", "", "STOKEN Cookie 值（配合 --mode bduss，可选）")
	return cmd
}

// loginBDUSS 走浏览器 Cookie 方式。
//
// ⚠️ 非官方通道，实现前必须把风险讲清楚：违反百度服务条款、有风控与封号风险、
// 接口随时可能变、Cookie 会随浏览器登录态失效。
func loginBDUSS(ctx context.Context, a *app, bduss, stoken string) error {
	fmt.Fprintln(os.Stdout, "━━━━━━ 百度网盘授权（BDUSS Cookie 模式）━━━━━━")
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "⚠️  这是非官方通道，使用前请知悉：")
	fmt.Fprintln(os.Stdout, "   • 违反百度服务条款，存在风控与封号风险")
	fmt.Fprintln(os.Stdout, "   • BDUSS 等同于账号密码，泄漏即账号被盗")
	fmt.Fprintln(os.Stdout, "   • 网页接口无文档无 SLA，百度调整后随时可能失效")
	fmt.Fprintln(os.Stdout, "   • 浏览器退出登录 / 改密码会让 Cookie 立即失效")
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "获取方式：")
	fmt.Fprintln(os.Stdout, "   1. 用 Chrome/Edge 登录 https://pan.baidu.com")
	fmt.Fprintln(os.Stdout, "   2. F12 → Application(应用) → Storage → Cookies → https://pan.baidu.com")
	fmt.Fprintln(os.Stdout, "   3. 复制 BDUSS 的值（很长一串，不含引号）；建议同时复制 STOKEN")
	fmt.Fprintln(os.Stdout)

	if strings.TrimSpace(bduss) == "" {
		fmt.Fprint(os.Stdout, "请粘贴 BDUSS: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			return fmt.Errorf("读取输入失败: %w", err)
		}
		bduss = strings.TrimSpace(line)
	}
	bduss = stripCookieValue(bduss, "BDUSS")
	if bduss == "" {
		return errors.New("未提供 BDUSS")
	}

	if strings.TrimSpace(stoken) == "" {
		fmt.Fprint(os.Stdout, "请粘贴 STOKEN（可留空直接回车）: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		stoken = strings.TrimSpace(line)
	}
	stoken = stripCookieValue(stoken, "STOKEN")

	ck := &baidu.CookieSet{BDUSS: bduss, STOKEN: stoken}

	// 先验证再落盘：避免把无效 Cookie 写进去后让人以为已经登录成功
	a.cfg.Baidu.BDUSS = bduss
	a.cfg.Baidu.STOKEN = stoken
	bd, err := a.newBaiduClient(ctx, true)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "正在验证 Cookie ...")

	quota, qerr := bd.Quota(ctx)
	acct, aerr := bd.Account(ctx)
	if qerr != nil && aerr != nil {
		return fmt.Errorf("Cookie 验证失败（quota: %v；account: %v）；"+
			"请确认已登录 pan.baidu.com 且复制的是完整 BDUSS 值", qerr, aerr)
	}

	if acct != nil && acct.Name != "" {
		ck.Account = acct.Name
	}
	store, err := a.cookieStore()
	if err != nil {
		return err
	}
	if err := store.Save(ck); err != nil {
		return fmt.Errorf("保存 Cookie 失败: %w", err)
	}

	fmt.Fprintln(os.Stdout, "✓ Cookie 验证通过并已保存")
	if acct != nil {
		fmt.Fprintf(os.Stdout, "  账号:     %s\n", valueOrDash(acct.Name))
		fmt.Fprintf(os.Stdout, "  会员类型: %s\n", acct.VipDesc)
		if !acct.IsSVIP() {
			fmt.Fprintln(os.Stdout, "  ⚠ 非 SVIP：百度按账号身份限速，普通账号常在几十~几百 KB/s，多线程无法突破")
		}
	}
	if quota != nil && qerr == nil {
		fmt.Fprintf(os.Stdout, "  网盘容量: %s / %s\n",
			humanBytesShort(quota.Used), humanBytesShort(quota.Total))
	}
	fmt.Fprintf(os.Stdout, "  Cookie 文件: %s（权限 0600）\n", store.Path())
	fmt.Fprintln(os.Stdout)
	// cookie.json 一旦存在，配置加载时会自动把 mode 判定为 bduss，
	// 用户不必再手工改配置文件。
	fmt.Fprintln(os.Stdout, "✓ 已保存 Cookie，后续命令会自动使用 bduss 模式（无需修改配置文件）。")
	fmt.Fprintln(os.Stdout, "  如需强制指定，可加全局参数 --baidu-mode bduss|oauth")
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "下一步：")
	fmt.Fprintln(os.Stdout, "  baidu-oss doctor        # 完整体检")
	fmt.Fprintln(os.Stdout, "  baidu-oss ls /          # Cookie 模式可访问全盘，不受 /apps/ 限制")
	return nil
}

// stripCookieValue 容忍用户直接粘贴整段 Cookie 串。
//
// 例如粘贴 "BDUSS=xxx; STOKEN=yyy; BAIDUID=zzz" 时，只取 BDUSS 的值。
func stripCookieValue(s, key string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "=") {
		return s
	}
	for _, part := range strings.Split(s, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), key) {
			return strings.TrimSpace(kv[1])
		}
	}
	return s
}

// humanBytesShort 是 CLI 层的字节格式化（避免为此引入 transfer 包）。
func humanBytesShort(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// loginDevice 走设备码模式。
func loginDevice(ctx context.Context, a *app, o *baidu.OAuther, timeout time.Duration) error {
	dc, err := o.RequestDeviceCode(ctx)
	if err != nil {
		return fmt.Errorf("申请设备码失败: %w", err)
	}

	verification := dc.VerificationURL
	if verification == "" {
		verification = "https://openapi.baidu.com/device"
	}

	fmt.Fprintln(os.Stdout, "━━━━━━ 百度网盘授权（设备码模式）━━━━━━")
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "方式一：在浏览器打开下面的网址，并输入验证码")
	fmt.Fprintf(os.Stdout, "  网址:   %s\n", verification)
	fmt.Fprintf(os.Stdout, "  验证码: %s\n", bold(dc.UserCode))
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "方式二：用手机扫码打开（百度 App / 微信扫码均可）")
	fmt.Fprintf(os.Stdout, "  %s\n", firstNonEmptyStr(dc.QRCodeURL, dc.MobileQRContent(a.cfg.Baidu.OAuthURL)))
	fmt.Fprintln(os.Stdout)
	fmt.Fprintf(os.Stdout, "设备码有效期 %d 秒，每 %d 秒轮询一次。等待授权中...\n",
		dc.ExpiresIn, dc.Interval)
	fmt.Fprintln(os.Stdout)

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	lastPrint := time.Time{}
	token, err := o.PollDeviceToken(waitCtx, dc, func(elapsed, remaining time.Duration) {
		// 每 15 秒提示一次剩余时间，避免刷屏
		if time.Since(lastPrint) >= 15*time.Second {
			lastPrint = time.Now()
			fmt.Fprintf(os.Stdout, "  ... 仍在等待授权（已等 %s，剩余 %s）\n", elapsed, remaining)
		}
	})
	if err != nil {
		return fmt.Errorf("设备码授权失败: %w", err)
	}
	return afterLogin(ctx, a, o, token)
}

// loginAuthCode 走授权码模式。
func loginAuthCode(ctx context.Context, a *app, o *baidu.OAuther, code string) error {
	authURL := o.AuthorizeURL()

	fmt.Fprintln(os.Stdout, "━━━━━━ 百度网盘授权（授权码模式）━━━━━━")
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "请在**有浏览器的设备**上打开下面的网址并同意授权：")
	fmt.Fprintf(os.Stdout, "\n  %s\n\n", authURL)
	fmt.Fprintf(os.Stdout, "授权后浏览器会跳到 %s\n", baidu.OOBRedirectURL)
	fmt.Fprintln(os.Stdout, "把地址栏里 code= 后面的那一串复制下来（10 分钟内有效，且只能用一次）。")

	if strings.TrimSpace(code) == "" {
		fmt.Fprint(os.Stdout, "\n请粘贴 code: ")
		reader := bufio.NewReader(os.Stdin)
		line, err := reader.ReadString('\n')
		if err != nil {
			return fmt.Errorf("读取输入失败: %w", err)
		}
		code = strings.TrimSpace(line)
	}
	if code == "" {
		return errors.New("未提供授权码")
	}
	// 用户可能整段粘贴了回调 URL，这里帮他把 code 抠出来
	code = extractCode(code)

	token, err := o.ExchangeCode(ctx, code, a.cfg.Baidu.RedirectURI)
	if err != nil {
		return fmt.Errorf("用授权码换取令牌失败: %w", err)
	}
	return afterLogin(ctx, a, o, token)
}

// afterLogin 在拿到令牌后补全账号信息并做健康提示。
func afterLogin(ctx context.Context, a *app, o *baidu.OAuther, token *baidu.Token) error {
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "✓ 授权成功")

	// 立刻用 uinfo 探活并取回账号信息（这也是官方推荐的令牌有效性验证方式）
	client := baidu.NewClient(o, token, baidu.Options{
		BaseURL:   a.cfg.Baidu.BaseURL,
		UserAgent: a.cfg.Baidu.UserAgent,
		QPS:       a.cfg.Baidu.QPS,
		Retry:     a.retryConfig(),
		Log:       a.log,
	})

	info, err := client.UserInfo(ctx)
	if err != nil {
		fmt.Fprintf(os.Stdout, "⚠ 令牌已保存，但获取用户信息失败: %v\n", err)
		fmt.Fprintf(os.Stdout, "  有效期至: %s\n", token.ExpiresAt.Format(time.RFC3339))
		return nil
	}

	token.Account = firstNonEmptyStr(info.NetdiskName, info.BaiduName)
	if store, serr := a.tokenStore(); serr == nil {
		if perr := store.Save(token); perr != nil {
			a.log.Warn("保存账号标注失败", "err", perr)
		}
	}

	fmt.Fprintf(os.Stdout, "  百度账号:   %s\n", valueOrDash(info.BaiduName))
	fmt.Fprintf(os.Stdout, "  网盘昵称:   %s\n", valueOrDash(info.NetdiskName))
	fmt.Fprintf(os.Stdout, "  用户 UK:    %d\n", info.UK)
	fmt.Fprintf(os.Stdout, "  会员类型:   %s\n", info.VipTypeName())
	fmt.Fprintf(os.Stdout, "  令牌作用域: %s\n", valueOrDash(token.Scope))
	fmt.Fprintf(os.Stdout, "  有效期至:   %s（剩余 %s）\n",
		token.ExpiresAt.Format("2006-01-02 15:04:05"), token.Remaining().Round(time.Hour))
	if store, serr := a.tokenStore(); serr == nil {
		fmt.Fprintf(os.Stdout, "  令牌文件:   %s\n", store.Path())
	}

	// 速度预期管理：这是本项目最容易踩的坑，必须在授权成功时就讲清楚
	fmt.Fprintln(os.Stdout)
	if !info.IsSVIP() {
		fmt.Fprintln(os.Stdout, "⚠ 当前账号不是超级会员(SVIP)。")
		fmt.Fprintln(os.Stdout, "  百度官方明确：开放平台 API 的下载速度与网盘客户端一致，按账号身份限速。")
		fmt.Fprintln(os.Stdout, "  社区实测普通账号常被限在几十~几百 KB/s，且**多线程无法突破**（限速按账号，")
		fmt.Fprintln(os.Stdout, "  不按连接）。搬运大文件耗时会以小时计，请据此规划；如需实际可用的速度，")
		fmt.Fprintln(os.Stdout, "  请用 SVIP 账号授权。")
	} else {
		fmt.Fprintln(os.Stdout, "✓ 超级会员账号，下载速度不受普通用户档位限制。")
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "下一步建议：")
	fmt.Fprintln(os.Stdout, "  baidu-oss doctor                 # 检查 OSS 配置与内网连通性")
	fmt.Fprintln(os.Stdout, "  baidu-oss ls /apps/<你的应用名>/  # 确认可访问的目录")
	return nil
}

func newAuthStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "查看当前授权状态",
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			// Cookie 模式：状态来自 cookie.json
			if a.cfg.IsBDUSS() {
				return showBDUSSStatus(ctx, a)
			}

			token, err := a.loadToken()
			if err != nil {
				return err
			}
			if token == nil || token.AccessToken == "" {
				fmt.Fprintln(os.Stdout, "尚未授权。请执行: baidu-oss auth login")
				return nil
			}

			fmt.Fprintf(os.Stdout, "令牌文件:   %s\n", a.cfg.TokenPath())
			fmt.Fprintf(os.Stdout, "账号:       %s\n", valueOrDash(token.Account))
			fmt.Fprintf(os.Stdout, "作用域:     %s\n", valueOrDash(token.Scope))
			fmt.Fprintf(os.Stdout, "获取时间:   %s\n", token.ObtainedAt.Format(time.RFC3339))
			fmt.Fprintf(os.Stdout, "过期时间:   %s\n", token.ExpiresAt.Format(time.RFC3339))
			fmt.Fprintf(os.Stdout, "剩余:       %s\n", token.Remaining().Round(time.Minute))
			fmt.Fprintf(os.Stdout, "有刷新令牌: %v\n", token.RefreshToken != "")
			fmt.Fprintf(os.Stdout, "本地判断:   %s\n", map[bool]string{true: "已过期（下次调用会自动刷新）", false: "有效"}[token.Expired()])

			if !token.Expired() {
				bd, cerr := a.newBaiduClient(ctx, true)
				if cerr == nil {
					if info, ierr := bd.UserInfo(ctx); ierr == nil {
						fmt.Fprintln(os.Stdout)
						fmt.Fprintln(os.Stdout, "—— 服务端校验 ——")
						fmt.Fprintf(os.Stdout, "百度账号:   %s\n", valueOrDash(info.BaiduName))
						fmt.Fprintf(os.Stdout, "网盘昵称:   %s\n", valueOrDash(info.NetdiskName))
						fmt.Fprintf(os.Stdout, "会员类型:   %s\n", info.VipTypeName())
						fmt.Fprintf(os.Stdout, "UK:         %d\n", info.UK)
					} else {
						fmt.Fprintf(os.Stdout, "\n⚠ 服务端校验失败: %v\n", ierr)
					}
				}
			}
			return nil
		},
	}
}

// showBDUSSStatus 展示 Cookie 模式下的授权状态。
func showBDUSSStatus(ctx context.Context, a *app) error {
	ck, err := a.loadCookie()
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stdout, "鉴权模式:   bduss（浏览器 Cookie，非官方通道）")
	if ck == nil || ck.BDUSS == "" {
		fmt.Fprintln(os.Stdout, "尚未配置 Cookie。请执行: baidu-oss auth login --mode bduss")
		return nil
	}
	fmt.Fprintf(os.Stdout, "Cookie 文件: %s\n", a.cfg.CookiePath())
	fmt.Fprintf(os.Stdout, "凭证:       %s\n", baidu.NewBDUSSCredential(
		ck.BDUSS, ck.STOKEN, ck.PTOKEN, ck.ExtraCookies, a.cfg.Baidu.UserAgent).Describe())
	if !ck.SavedAt.IsZero() {
		fmt.Fprintf(os.Stdout, "保存时间:   %s（距今 %s）\n",
			ck.SavedAt.Format(time.RFC3339), time.Since(ck.SavedAt).Round(time.Hour))
	}
	fmt.Fprintln(os.Stdout, "下载 UA:    "+a.cfg.Baidu.UserAgent)
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "⚠️  Cookie 没有明确过期时间，浏览器退出登录或改密码会立即失效。")
	fmt.Fprintln(os.Stdout, "   失效时接口会返回 errno=-6/20016 或被重定向到登录页，届时需重新复制。")

	bd, berr := a.newBaiduClient(ctx, true)
	if berr != nil {
		fmt.Fprintf(os.Stdout, "\n✗ 无法构造客户端: %v\n", berr)
		return nil
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "—— 服务端校验 ——")
	if acct, aerr := bd.Account(ctx); aerr != nil {
		fmt.Fprintf(os.Stdout, "✗ 账号信息获取失败: %v\n", aerr)
	} else {
		fmt.Fprintf(os.Stdout, "账号:       %s\n", valueOrDash(acct.Name))
		fmt.Fprintf(os.Stdout, "会员类型:   %s\n", acct.VipDesc)
	}
	if q, qerr := bd.Quota(ctx); qerr != nil {
		fmt.Fprintf(os.Stdout, "✗ 容量获取失败: %v\n", qerr)
	} else {
		fmt.Fprintf(os.Stdout, "网盘容量:   %s / %s\n", humanBytesShort(q.Used), humanBytesShort(q.Total))
	}
	return nil
}

func newAuthRefreshCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "refresh",
		Short: "手动刷新 access_token",
		Long: `手动用 refresh_token 换取新的 access_token。

通常不需要手动执行 —— 程序会在检测到过期时自动刷新。
这个命令主要用于：
  • 验证 refresh_token 是否还有效
  • 在长时间任务开始前先把令牌刷新好

⚠️ 百度的 refresh_token 只能使用一次，刷新成功后必须使用响应里返回的新值。
   刷新失败会导致旧 refresh_token 立即失效，此时只能重新 auth login。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			token, err := a.loadToken()
			if err != nil {
				return err
			}
			if token == nil || token.RefreshToken == "" {
				return errors.New("没有 refresh_token，请执行 baidu-oss auth login 重新授权")
			}
			o, err := a.newOAuther()
			if err != nil {
				return err
			}
			old := token.AccessToken
			newToken, err := o.Refresh(ctx, token.RefreshToken)
			if err != nil {
				return fmt.Errorf("刷新失败（旧 refresh_token 可能已失效，需重新授权）: %w", err)
			}
			newToken.Account = token.Account
			fmt.Fprintln(os.Stdout, "✓ 刷新成功")
			fmt.Fprintf(os.Stdout, "  access_token 已变更: %v\n", newToken.AccessToken != old)
			fmt.Fprintf(os.Stdout, "  有效期至: %s（剩余 %s）\n",
				newToken.ExpiresAt.Format("2006-01-02 15:04:05"),
				newToken.Remaining().Round(time.Hour))
			return nil
		},
	}
}

func newAuthLogoutCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "logout",
		Short: "删除本地保存的令牌",
		Long: `删除本地保存的 token.json。

注意：这只是删除本地副本，**不会**在百度侧撤销授权。
如需彻底解除授权，请到百度网盘的"授权管理"页面操作。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			p := a.cfg.TokenPath()
			_, tokenMissing := os.Stat(p)
			_, cookieMissing := os.Stat(a.cfg.CookiePath())
			if errors.Is(tokenMissing, os.ErrNotExist) && errors.Is(cookieMissing, os.ErrNotExist) {
				fmt.Fprintf(os.Stdout, "没有令牌或 Cookie 文件: %s / %s\n", p, a.cfg.CookiePath())
				return nil
			}
			if errors.Is(tokenMissing, os.ErrNotExist) && !errors.Is(cookieMissing, os.ErrNotExist) {
				// 只有 Cookie，没有令牌
				if store, serr := a.cookieStore(); serr == nil {
					if derr := store.Delete(); derr != nil {
						return derr
					}
					fmt.Fprintf(os.Stdout, "✓ 已删除 %s\n", a.cfg.CookiePath())
				}
				return nil
			}
			if !yes {
				fmt.Fprintf(os.Stdout, "将删除 %s，继续？[y/N] ", p)
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				if !strings.EqualFold(strings.TrimSpace(line), "y") {
					fmt.Fprintln(os.Stdout, "已取消")
					return nil
				}
			}
			if err := os.Remove(p); err != nil {
				return fmt.Errorf("删除令牌文件失败: %w", err)
			}
			fmt.Fprintf(os.Stdout, "✓ 已删除 %s\n", p)

			// Cookie 模式下还要清理 cookie.json
			cp := a.cfg.CookiePath()
			if _, err := os.Stat(cp); err == nil {
				if store, serr := a.cookieStore(); serr == nil {
					if derr := store.Delete(); derr != nil {
						fmt.Fprintf(os.Stdout, "⚠ 删除 Cookie 文件失败: %v\n", derr)
					} else {
						fmt.Fprintf(os.Stdout, "✓ 已删除 %s\n", cp)
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "跳过确认")
	return cmd
}

func newAuthURLCmd() *cobra.Command {
	var mode string
	cmd := &cobra.Command{
		Use:   "url",
		Short: "只打印授权网址，不执行授权",
		Long:  `打印授权网址后退出。适合把网址发给别人、或写进自动化脚本的第一步。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			if err := a.cfg.RequireBaidu(); err != nil {
				return err
			}
			o, err := a.newOAuther()
			if err != nil {
				return err
			}
			if strings.EqualFold(mode, "code") {
				fmt.Fprintln(os.Stdout, o.AuthorizeURL())
				return nil
			}
			dc, err := o.RequestDeviceCode(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "验证码:     %s\n", dc.UserCode)
			fmt.Fprintf(os.Stdout, "授权页:     %s\n", valueOrDash(dc.VerificationURL))
			fmt.Fprintf(os.Stdout, "二维码:     %s\n", firstNonEmptyStr(dc.QRCodeURL, dc.MobileQRContent(a.cfg.Baidu.OAuthURL)))
			fmt.Fprintf(os.Stdout, "有效期:     %d 秒\n", dc.ExpiresIn)
			return nil
		},
	}
	cmd.Flags().StringVar(&mode, "mode", "device", "device | code")
	return cmd
}

// extractCode 从用户粘贴的内容里提取 code。
// 支持直接粘贴 code，也支持粘贴整段回调 URL。
func extractCode(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	if !strings.Contains(s, "code=") {
		return s
	}
	// 形如 http://openapi.baidu.com/oauth/2.0/login_success?code=XXX&session_secret=...
	for _, part := range strings.FieldsFunc(s, func(r rune) bool {
		return r == '?' || r == '&' || r == '#' || r == ' '
	}) {
		if strings.HasPrefix(part, "code=") {
			return strings.TrimPrefix(part, "code=")
		}
	}
	return s
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func valueOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// bold 在 TTY 下加粗显示验证码，便于用户一眼看到。
func bold(s string) string {
	if s == "" {
		return s
	}
	if f, ok := isStdoutTTY(); ok && !f {
		return s
	}
	return "\033[1m" + s + "\033[0m"
}

func isStdoutTTY() (bool, bool) {
	st, err := os.Stdout.Stat()
	if err != nil {
		return false, false
	}
	return st.Mode()&os.ModeCharDevice != 0, true
}
