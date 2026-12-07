package cli

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/hdmlgzs/baidu-oss/internal/ossx"
	"github.com/hdmlgzs/baidu-oss/internal/transfer"
)

func newResumeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "resume",
		Short: "查看与清理断点续传状态",
		Long: `查看和清理断点续传状态。

背景：分片上传进行中时，已上传的分片会以"未完成的分片上传"形式存在于 OSS，
**照常占用存储并计费**，在对象列表里看不到，只能在分片上传列表里看到。
正常流程下任务成功会自动清理；但如果任务被彻底放弃、或者源文件变了导致
续传会话作废，就需要用这里的命令手动清理，否则会产生持续的费用。`,
	}
	cmd.AddCommand(newResumeListCmd(), newResumeCleanCmd(), newResumeLedgerCmd())
	return cmd
}

func newResumeListCmd() *cobra.Command {
	var remote bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "列出本地续传会话（可加 --remote 同时列出 OSS 侧未完成分片）",
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			store, ledger, err := a.newState()
			if err != nil {
				return err
			}

			sessions, err := store.List()
			if err != nil {
				return err
			}

			fmt.Fprintln(os.Stdout, "━━━ 本地续传会话 ━━━")
			if len(sessions) == 0 {
				fmt.Fprintln(os.Stdout, "（无）—— 没有传了一半的文件")
			} else {
				w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
				fmt.Fprintln(w, "对象键\t大小\t已传\t进度\t分片数\t更新时间\tupload_id")
				for _, s := range sessions {
					done := s.BytesUploaded()
					pct := 0.0
					if s.TotalSize > 0 {
						pct = float64(done) / float64(s.TotalSize) * 100
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%.1f%%\t%d\t%s\t%s\n",
						truncKey(s.ObjectKey),
						transfer.HumanBytes(s.TotalSize),
						transfer.HumanBytes(done),
						pct,
						len(s.Parts),
						s.UpdatedAt.Format("01-02 15:04"),
						truncID(s.UploadID))
				}
				w.Flush()
				fmt.Fprintf(os.Stdout, "\n共 %d 个未完成会话。重跑原来的 cp/sync 命令即可续传。\n", len(sessions))
			}

			fmt.Fprintln(os.Stdout)
			fmt.Fprintf(os.Stdout, "账本记录: %d 条（%s）\n", ledger.Len(), ledgerPath(a))

			if !remote {
				return nil
			}

			fmt.Fprintln(os.Stdout)
			fmt.Fprintln(os.Stdout, "━━━ OSS 侧未完成的分片上传 ━━━")
			oc, err := a.newOSSClient(ctx)
			if err != nil {
				return err
			}
			pending, err := oc.ListPendingUploads(ctx, "")
			if err != nil {
				return fmt.Errorf("查询失败（需要 oss:ListMultipartUploads 权限）: %w", err)
			}
			if len(pending) == 0 {
				fmt.Fprintln(os.Stdout, "（无）")
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "对象键\t发起时间\tupload_id")
			for _, p := range pending {
				fmt.Fprintf(w, "%s\t%s\t%s\n",
					truncKey(p.Key), p.Initiated.Local().Format("2006-01-02 15:04"), truncID(p.UploadID))
			}
			w.Flush()
			fmt.Fprintf(os.Stdout, "\n共 %d 个，它们**照常占用存储并计费**。\n", len(pending))
			fmt.Fprintln(os.Stdout, "确认不再续传后用 `baidu-oss resume clean` 清理。")
			return nil
		},
	}
	cmd.Flags().BoolVar(&remote, "remote", false, "同时列出 OSS 侧未完成的分片上传")
	return cmd
}

func newResumeCleanCmd() *cobra.Command {
	var (
		all       bool
		olderThan time.Duration
		yes       bool
		dryRun    bool
	)
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "清理续传会话并取消 OSS 侧对应的分片上传",
		Long: `清理断点续传状态。

做两件事：
  1. 调用 OSS AbortMultipartUpload 取消未完成的分片上传，释放已占用的存储空间
  2. 删除本地的会话文件

默认只清理"本地有会话记录"的那些。加 --all 会额外扫描 OSS 侧全部未完成的
分片上传（包括本地记录已丢失的孤儿碎片）一并清理。

⚠️ 清理后这些文件的传输进度就彻底没了，需要从头重传。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			store, _, err := a.newState()
			if err != nil {
				return err
			}

			type target struct {
				key      string
				uploadID string
				from     string
			}
			var targets []target

			sessions, err := store.List()
			if err != nil {
				return err
			}
			cutoff := time.Time{}
			if olderThan > 0 {
				cutoff = time.Now().Add(-olderThan)
			}
			for _, s := range sessions {
				if !cutoff.IsZero() && s.UpdatedAt.After(cutoff) {
					continue
				}
				targets = append(targets, target{s.ObjectKey, s.UploadID, "本地会话"})
			}

			var oc *ossx.Client
			if all {
				oc, err = a.newOSSClient(ctx)
				if err != nil {
					return err
				}
				pending, perr := oc.ListPendingUploads(ctx, "")
				if perr != nil {
					return fmt.Errorf("查询 OSS 未完成分片失败: %w", perr)
				}
				known := map[string]bool{}
				for _, t := range targets {
					known[t.key+"|"+t.uploadID] = true
				}
				for _, p := range pending {
					if !known[p.Key+"|"+p.UploadID] {
						targets = append(targets, target{p.Key, p.UploadID, "OSS 孤儿碎片"})
					}
				}
			}

			if len(targets) == 0 {
				fmt.Fprintln(os.Stdout, "没有需要清理的续传状态。")
				return nil
			}

			fmt.Fprintf(os.Stdout, "将清理 %d 个未完成的分片上传：\n", len(targets))
			for _, t := range targets {
				fmt.Fprintf(os.Stdout, "  • %s  (%s, upload_id=%s)\n", t.key, t.from, truncID(t.uploadID))
			}

			if dryRun {
				fmt.Fprintln(os.Stdout, "\n[dry-run] 未执行任何清理。")
				return nil
			}
			if !yes {
				fmt.Fprint(os.Stdout, "\n这些进度将无法恢复，确认清理？[y/N] ")
				if !confirm() {
					fmt.Fprintln(os.Stdout, "已取消")
					return nil
				}
			}

			if oc == nil {
				oc, err = a.newOSSClient(ctx)
				if err != nil {
					return err
				}
			}

			var okCount, failCount int
			for _, t := range targets {
				if aerr := oc.Abort(ctx, t.key, t.uploadID); aerr != nil {
					failCount++
					fmt.Fprintf(os.Stdout, "  ✗ 取消 %s 失败: %v\n", t.key, aerr)
				} else {
					okCount++
				}
				if derr := store.Delete(t.key); derr != nil {
					fmt.Fprintf(os.Stdout, "  ⚠ 删除本地会话失败: %v\n", derr)
				}
			}
			fmt.Fprintf(os.Stdout, "\n✓ 已取消 %d 个，失败 %d 个。\n", okCount, failCount)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "同时清理 OSS 侧所有未完成的分片上传（含本地无记录的孤儿碎片）")
	durationFlag(cmd.Flags(), &olderThan, "older-than",
		"只清理更新时间早于该时长的会话，如 24h / 7d / 2w")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "跳过确认")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "只列出将要清理的内容")
	return cmd
}

func newResumeLedgerCmd() *cobra.Command {
	var compact bool
	cmd := &cobra.Command{
		Use:   "ledger",
		Short: "查看/压缩已完成文件账本",
		Long: `查看 sync 命令用来判断"已传过"的账本。

账本是 JSONL 追加写的，同一对象多次传输会留下多条记录（读取时以最后一条为准）。
记录多了以后用 --compact 重写一次，去掉历史条目。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			_, ledger, err := a.newState()
			if err != nil {
				return err
			}
			if compact {
				if err := ledger.Compact(); err != nil {
					return err
				}
				fmt.Fprintf(os.Stdout, "✓ 已压缩账本，当前 %d 条：%s\n", ledger.Len(), ledgerPath(a))
				return nil
			}
			fmt.Fprintf(os.Stdout, "账本文件: %s\n", ledgerPath(a))
			fmt.Fprintf(os.Stdout, "记录条数: %d\n", ledger.Len())
			fmt.Fprintf(os.Stdout, "\n账本按对象键索引，内容可直接查看该 JSONL 文件；"+
				"记录变多后用 --compact 整理。\n")
			return nil
		},
	}
	cmd.Flags().BoolVar(&compact, "compact", false, "重写账本，去除同一对象键的历史记录")
	return cmd
}

func ledgerPath(a *app) string {
	return a.cfg.Transfer.StateDir + "/ledger.jsonl"
}

func truncKey(k string) string {
	const max = 60
	if len(k) <= max {
		return k
	}
	return "..." + k[len(k)-max:]
}

func truncID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

// confirm 从标准输入读取一行确认。
func confirm() bool {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}
