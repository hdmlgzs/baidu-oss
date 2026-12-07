package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/hdmlgzs/baidu-oss/internal/baidu"
	"github.com/hdmlgzs/baidu-oss/internal/transfer"
)

func newLsCmd() *cobra.Command {
	var (
		recursive bool
		long      bool
		asJSON    bool
		limit     int
		order     string
		desc      bool
	)

	cmd := &cobra.Command{
		Use:   "ls [网盘路径]",
		Short: "列出网盘目录内容",
		Long: `列出网盘目录内容，用于确认路径和可访问范围。

⚠️ 重要：未通过上线审核的开放平台应用，默认**只能访问 /apps/<应用名>/ 目录**
（在网盘客户端里显示为「我的应用数据/<应用名>」）。列其它目录会得到
errno=-7（无权访问）或 20020（路径不在允许范围内），这是平台限制而非 bug。

示例:
  baidu-oss ls /apps/MyApp/
  baidu-oss ls /apps/MyApp/data -l          # 显示大小/时间/fs_id
  baidu-oss ls /apps/MyApp -r               # 递归列出整个子树
  baidu-oss ls /apps/MyApp -r --json        # JSON 输出，便于管道处理`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			dir := "/"
			if len(args) == 1 {
				dir = args[0]
			}

			bd, err := a.newBaiduClient(ctx, true)
			if err != nil {
				return err
			}

			ord := baidu.ListOrder(order)
			switch ord {
			case baidu.OrderName, baidu.OrderTime, baidu.OrderSize:
			default:
				return fmt.Errorf("--order 只能是 name|time|size，收到 %q", order)
			}

			var entries []baidu.FileEntry
			if recursive {
				err = bd.Walk(ctx, dir, baidu.WalkOptions{
					UseListAll:  true,
					IncludeDirs: true,
					Order:       ord,
					Desc:        desc,
				}, func(e baidu.FileEntry) error {
					if limit > 0 && len(entries) >= limit {
						return errStopWalk
					}
					entries = append(entries, e)
					return nil
				})
				if err != nil && !errors.Is(err, errStopWalk) {
					return err
				}
			} else {
				entries, err = bd.ListDir(ctx, dir, ord, desc)
				if err != nil {
					return err
				}
				if limit > 0 && len(entries) > limit {
					entries = entries[:limit]
				}
			}

			if asJSON {
				return writeJSON(entries)
			}
			printEntries(entries, long, recursive)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "递归列出整个子树（使用 listall 接口）")
	cmd.Flags().BoolVarP(&long, "long", "l", false, "显示大小、修改时间、fs_id")
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 输出")
	cmd.Flags().IntVar(&limit, "limit", 0, "最多显示多少条（0 表示不限）")
	cmd.Flags().StringVar(&order, "order", "name", "排序字段: name|time|size")
	cmd.Flags().BoolVar(&desc, "desc", false, "降序排列")
	return cmd
}

// errStopWalk 是遍历的内部控制信号，用 errors.Is 识别而不是字符串匹配。
var errStopWalk = errors.New("达到 --limit 上限，停止遍历")

func printEntries(entries []baidu.FileEntry, long, recursive bool) {
	if len(entries) == 0 {
		fmt.Fprintln(os.Stdout, "（空目录，或没有符合条件的条目）")
		return
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if long {
		if recursive {
			fmt.Fprintln(w, "类型\t大小\t修改时间\tfs_id\t路径")
		} else {
			fmt.Fprintln(w, "类型\t大小\t修改时间\tfs_id\t名称")
		}
	} else {
		if recursive {
			fmt.Fprintln(w, "类型\t路径")
		} else {
			fmt.Fprintln(w, "类型\t名称")
		}
	}

	var totalSize int64
	var dirs, files int
	for _, e := range entries {
		typ := "文件"
		if e.IsDirectory() {
			typ = "目录"
			dirs++
		} else {
			files++
			totalSize += e.Size
		}

		display := e.FileName()
		if display == "" {
			display = e.Path
		}
		if recursive {
			display = e.Path
		} else if e.IsDirectory() {
			display += "/"
		}

		if long {
			mtime := "-"
			if t := e.ModifiedTime(); !t.IsZero() {
				mtime = t.Format("2006-01-02 15:04")
			}
			size := "-"
			if !e.IsDirectory() {
				size = transfer.HumanBytes(e.Size)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", typ, size, mtime, e.FSID, display)
		} else {
			fmt.Fprintf(w, "%s\t%s\n", typ, display)
		}
	}
	w.Flush()

	fmt.Fprintf(os.Stdout, "\n共 %d 项（%d 个目录，%d 个文件", len(entries), dirs, files)
	if files > 0 {
		fmt.Fprintf(os.Stdout, "，合计 %s", transfer.HumanBytes(totalSize))
	}
	fmt.Fprintln(os.Stdout, "）")
}

func writeJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func newQuotaCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "quota",
		Short: "查看网盘容量与账号信息",
		Long: `查看授权账号的网盘容量、会员类型等信息。

会员类型直接决定 API 下载速度档位，是评估转存耗时的关键输入。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			bd, err := a.newBaiduClient(ctx, true)
			if err != nil {
				return err
			}

			// Account 会自动适配两种鉴权模式（OAuth 走 uinfo，BDUSS 走网页接口）
			acct, aerr := bd.Account(ctx)
			quota, qerr := bd.Quota(ctx)

			if asJSON {
				return writeJSON(map[string]any{
					"mode":        bd.Credential().Mode(),
					"profile":     bd.Profile(),
					"account":     acct,
					"account_err": errString(aerr),
					"quota":       quota,
					"quota_err":   errString(qerr),
				})
			}

			fmt.Fprintf(os.Stdout, "鉴权模式:   %s\n", bd.Credential().Mode())
			fmt.Fprintf(os.Stdout, "API 方言:   %s\n", bd.Profile())
			fmt.Fprintln(os.Stdout)
			fmt.Fprintln(os.Stdout, "━━━ 账号信息 ━━━")
			if aerr != nil {
				fmt.Fprintf(os.Stdout, "获取失败: %v\n", aerr)
			} else {
				fmt.Fprintf(os.Stdout, "账号:       %s\n", valueOrDash(acct.Name))
				if acct.UK != 0 {
					fmt.Fprintf(os.Stdout, "UK:         %d\n", acct.UK)
				}
				fmt.Fprintf(os.Stdout, "会员类型:   %s\n", acct.VipDesc)
				if !acct.IsSVIP() {
					fmt.Fprintln(os.Stdout, "            ⚠ 非 SVIP，下载速度会受账号级限速，搬运大文件耗时以小时计")
				}
			}

			fmt.Fprintln(os.Stdout)
			fmt.Fprintln(os.Stdout, "━━━ 网盘容量 ━━━")
			if qerr != nil {
				fmt.Fprintf(os.Stdout, "获取失败: %v\n", qerr)
			} else {
				fmt.Fprintf(os.Stdout, "总容量:     %s\n", transfer.HumanBytes(quota.Total))
				fmt.Fprintf(os.Stdout, "已用:       %s (%.1f%%)\n",
					transfer.HumanBytes(quota.Used), usedPct(quota.Used, quota.Total))
				fmt.Fprintf(os.Stdout, "免费容量:   %s\n", transfer.HumanBytes(quota.Free))
				if quota.Expire {
					fmt.Fprintln(os.Stdout, "⚠ 有容量将在 7 天内到期")
				}
			}

			token := tokenOrNil(a)
			if token != nil {
				fmt.Fprintln(os.Stdout)
				fmt.Fprintln(os.Stdout, "━━━ 令牌 ━━━")
				fmt.Fprintf(os.Stdout, "有效期至:   %s（剩余 %s）\n",
					token.ExpiresAt.Format("2006-01-02 15:04:05"),
					token.Remaining().Round(time.Hour))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 输出")
	return cmd
}

func tokenOrNil(a *app) *baidu.Token {
	t, err := a.loadToken()
	if err != nil {
		return nil
	}
	return t
}

func usedPct(used, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return float64(used) / float64(total) * 100
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// newTabWriter 返回统一风格的表格写入器。
func newTabWriter() *tabwriter.Writer {
	return tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
}
