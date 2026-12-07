package cli

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/hdmlgzs/baidu-oss/internal/transfer"
)

// transferFlags 是 cp / sync 共用的一组标志。
type transferFlags struct {
	recursive    bool
	dryRun       bool
	overwrite    bool
	skipExisting bool
	useListAll   bool
	include      []string
	exclude      []string
	minSize      string
	maxSize      string
	abortOnError bool
	verifyCRC    bool
	since        string
	storageClass string
	budget       string
}

func (f *transferFlags) register(cmd *cobra.Command, defaultSkipExisting bool) {
	cmd.Flags().BoolVarP(&f.recursive, "recursive", "r", false, "递归处理目录")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "只列出将要传输的文件，不实际传输")
	cmd.Flags().BoolVar(&f.overwrite, "overwrite", false, "强制重传，忽略已存在检查")
	cmd.Flags().BoolVar(&f.skipExisting, "skip-existing", defaultSkipExisting,
		"若 OSS 已存在同名同大小对象则跳过（默认 "+strconv.FormatBool(defaultSkipExisting)+"）")
	cmd.Flags().BoolVar(&f.useListAll, "listall", true,
		"递归遍历时使用 listall 接口（翻页少；注意其频率建议 ≤8~10 次/分钟）")
	cmd.Flags().StringArrayVar(&f.include, "include", nil, "只处理匹配的文件（glob，可重复）")
	cmd.Flags().StringArrayVar(&f.exclude, "exclude", nil, "排除匹配的文件（glob，可重复）")
	cmd.Flags().StringVar(&f.minSize, "min-size", "", "只处理不小于该大小的文件，如 1MB")
	cmd.Flags().StringVar(&f.maxSize, "max-size", "", "只处理不大于该大小的文件，如 500MB")
	cmd.Flags().BoolVar(&f.abortOnError, "abort-on-error", false, "任一文件失败即终止整个任务（默认跑完其余文件）")
	cmd.Flags().BoolVar(&f.verifyCRC, "verify-crc", false,
		"传输后校验 CRC64（本地实算并与 OSS 对象比对；每个文件多一次 HEAD 请求）")
	cmd.Flags().StringVar(&f.storageClass, "storage-class", "",
		"覆盖存储类型: Standard|IA|Archive|ColdArchive|DeepColdArchive（长期归档用 Archive 可省 70%+）")
	cmd.Flags().StringVar(&f.budget, "budget", "",
		"本次任务的传输字节预算，达到即停，如 1TB / 500GB")
}

// buildRequest 把标志翻译成 transfer.Request。
func (f *transferFlags) buildRequest(src, dest string, a *app) (transfer.Request, error) {
	bucket, prefix, err := transfer.ParseDest(dest)
	if err != nil {
		return transfer.Request{}, err
	}

	minSize, err := parseSize(f.minSize)
	if err != nil {
		return transfer.Request{}, fmt.Errorf("--min-size 无效: %w", err)
	}
	maxSize, err := parseSize(f.maxSize)
	if err != nil {
		return transfer.Request{}, fmt.Errorf("--max-size 无效: %w", err)
	}
	if minSize > 0 && maxSize > 0 && minSize > maxSize {
		return transfer.Request{}, fmt.Errorf("--min-size(%d) 大于 --max-size(%d)", minSize, maxSize)
	}

	minMtime, err := parseSince(f.since)
	if err != nil {
		return transfer.Request{}, fmt.Errorf("--since 无效: %w", err)
	}

	budget, err := parseSize(f.budget)
	if err != nil {
		return transfer.Request{}, fmt.Errorf("--budget 无效: %w", err)
	}

	// --verify-crc 覆盖配置文件
	if f.verifyCRC {
		a.cfg.Transfer.VerifyCRC64 = true
	}
	// --storage-class 覆盖配置文件
	if strings.TrimSpace(f.storageClass) != "" {
		switch strings.ToLower(f.storageClass) {
		case "standard", "ia", "archive", "coldarchive", "cold_archive",
			"deepcoldarchive", "deep_cold_archive":
			a.cfg.OSS.StorageClass = f.storageClass
		default:
			return transfer.Request{}, fmt.Errorf(
				"--storage-class 取值非法: %q（可选 Standard|IA|Archive|ColdArchive|DeepColdArchive）",
				f.storageClass)
		}
	}

	return transfer.Request{
		SrcPath:      src,
		Recursive:    f.recursive,
		DestBucket:   bucket,
		DestPrefix:   prefix,
		DryRun:       f.dryRun,
		SkipExisting: f.skipExisting,
		Overwrite:    f.overwrite,
		UseListAll:   f.useListAll,
		MinMtime:     minMtime,
		Include:      f.include,
		Exclude:      f.exclude,
		MinSize:      minSize,
		MaxSize:      maxSize,
		BudgetBytes:  budget,
		AbortOnError: f.abortOnError,
	}, nil
}

func newCpCmd() *cobra.Command {
	f := &transferFlags{}

	cmd := &cobra.Command{
		Use:   "cp <网盘路径> <oss://bucket/前缀>",
		Short: "把网盘文件或目录转存到 OSS",
		Long: `把百度网盘的文件流式转存到阿里云 OSS，全程不落地。

目标地址写法的语义（与 ossutil / aws s3 cp 一致）：
  cp /apps/App/a.zip  oss://bk/backup/         →  backup/a.zip     （以 / 结尾 = 目录）
  cp /apps/App/a.zip  oss://bk/backup/b.zip    →  backup/b.zip     （单文件重命名）
  cp -r /apps/App/d   oss://bk/backup/         →  backup/<d 里的相对路径>
                                                注意：拷的是**目录内容**，不含 d 本身这一层

递归示例：
  # 把整个应用数据目录转存到 bucket 的 backup/2026/ 下
  baidu-oss cp -r /apps/MyApp/data oss://my-bucket/backup/2026/

  # 只传视频，跳过小于 10MB 的
  baidu-oss cp -r /apps/MyApp oss://my-bucket/v/ --include "*.mp4" --min-size 10MB

  # 先看看会传哪些，不实际动手
  baidu-oss cp -r /apps/MyApp oss://my-bucket/v/ --dry-run

中断后重跑同一条命令即可续传：已完成的文件会跳过，
传了一半的文件只补未完成的分片（分片级断点续传）。

⚠️ --skip-existing 默认开启：只有"账本里记录过且源文件指纹未变"或
   "OSS 上已有同名同大小对象"时才会跳过。需要强制重传请加 --overwrite。`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTransfer(cmd, args[0], args[1], f)
		},
	}
	f.register(cmd, true)
	return cmd
}

func newSyncCmd() *cobra.Command {
	f := &transferFlags{}

	cmd := &cobra.Command{
		Use:   "sync <网盘目录> <oss://bucket/前缀>",
		Short: "增量同步网盘目录到 OSS",
		Long: `增量同步：把网盘目录里"还没传过 / 已经变化"的文件转存到 OSS。

与 cp 的区别：
  • 强制递归（自动按目录处理）
  • 支持 --since 只同步最近修改的文件
  • 语义上就是"让 OSS 追上网盘"，因此默认跳过已存在且未变化的对象

判断"未变化"的依据是源文件指纹（fs_id + size + mtime + 云端 md5），
记录在本地账本 state/ledger.jsonl 里；账本没命中时会退化为 HEAD 请求
比对对象大小。

定时增量同步（ECS 上 crontab 示例，每天 03:30 同步近 2 天的变更）：
  30 3 * * * /usr/local/bin/baidu-oss sync /apps/MyApp/data \\
             oss://my-bucket/backup/ --since 48h --no-progress \\
             >> /var/log/baidu-oss.log 2>&1

⚠️ 本命令**只增不删**：网盘里删掉的文件不会从 OSS 删除。
   这是刻意的设计 —— 单向转存工具做级联删除风险太高。`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.recursive = true
			if f.since == "" {
				f.since = "0"
			}
			return runTransfer(cmd, args[0], args[1], f)
		},
	}
	f.register(cmd, true)
	cmd.Flags().StringVar(&f.since, "since", "",
		"只同步修改时间在该时长之内的文件，如 24h / 7d / 30m（默认不过滤）")
	return cmd
}

// runTransfer 是 cp / sync 的共同执行体。
func runTransfer(cmd *cobra.Command, src, dest string, f *transferFlags) error {
	a := rootApp
	ctx := cmd.Context()

	req, err := f.buildRequest(src, dest, a)
	if err != nil {
		return err
	}

	mgr, err := a.newManager(ctx)
	if err != nil {
		return describeErr(err)
	}

	// 把 endpoint 决策过程讲清楚 —— 这直接关系到是否产生公网流量费
	d := mgr.OSSDecision()
	fmt.Fprintf(os.Stdout, "OSS endpoint: %s  (内网: %v)\n", d.Resolved, d.Internal)
	fmt.Fprintf(os.Stdout, "  判定依据: %s\n", d.Reason)
	if !d.Internal {
		fmt.Fprintln(os.Stdout, "  ⚠ 当前走公网 endpoint，上传会产生公网流量费。")
		fmt.Fprintln(os.Stdout, "    若本程序运行在与 bucket 同 region 的 ECS 上，请用 --network internal")
	}
	fmt.Fprintln(os.Stdout)

	summary, err := mgr.Run(ctx, req)
	printSummary(summary, req)

	if err != nil {
		return describeErr(err)
	}
	return nil
}

func printSummary(s *transfer.Summary, req transfer.Request) {
	if s == nil {
		return
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "━━━━━━ 转存汇总 ━━━━━━")
	fmt.Fprintf(os.Stdout, "计划文件:   %d\n", s.Planned)
	fmt.Fprintf(os.Stdout, "成功:       %d\n", s.Succeeded)
	fmt.Fprintf(os.Stdout, "跳过:       %d\n", s.Skipped)
	fmt.Fprintf(os.Stdout, "失败:       %d\n", s.Failed)
	fmt.Fprintf(os.Stdout, "实际传输:   %s / 计划 %s\n",
		transfer.HumanBytes(s.BytesTransferred), transfer.HumanBytes(s.BytesPlanned))
	fmt.Fprintf(os.Stdout, "耗时:       %s\n", s.Elapsed.Round(time.Second))
	if s.BudgetBytes > 0 {
		fmt.Fprintf(os.Stdout, "预算:       %s\n", transfer.HumanBytes(s.BudgetBytes))
		if s.BudgetReached {
			fmt.Fprintf(os.Stdout, "            ✓ 已达到预算上限，剩余文件未处理（本次属正常结束）\n")
		} else {
			fmt.Fprintf(os.Stdout, "            （未用满预算，目录已处理完）\n")
		}
	}
	fmt.Fprintf(os.Stdout, "平均速率:   %s/s\n", transfer.HumanBytes(int64(s.AverageSpeed())))
	if s.Elapsed > 0 && s.AverageSpeed() > 0 {
		fmt.Fprintf(os.Stdout, "            （若远低于预期，多半是百度侧按账号限速，见 README「关于速度」）\n")
	}

	if len(s.Failures) > 0 {
		fmt.Fprintln(os.Stdout)
		fmt.Fprintf(os.Stdout, "失败明细（最多显示 20 条，共 %d 条）:\n", len(s.Failures))
		n := len(s.Failures)
		if n > 20 {
			n = 20
		}
		for _, f := range s.Failures[:n] {
			fmt.Fprintf(os.Stdout, "  • %s\n", f.SrcPath)
			if f.ObjectKey != "" {
				fmt.Fprintf(os.Stdout, "      → %s\n", f.ObjectKey)
			}
			fmt.Fprintf(os.Stdout, "      %v\n", f.Err)
		}
		fmt.Fprintln(os.Stdout)
		fmt.Fprintln(os.Stdout, "重跑同一条命令即可续传：已完成的文件会跳过，未完成的分片会接着传。")
		if !req.AbortOnError {
			fmt.Fprintln(os.Stdout, "（如需在第一个错误处立即停止，加 --abort-on-error）")
		}
	}
}

// parseSize 解析 "10MB" / "1.5G" / "500" 形式的容量。
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	s = strings.ToUpper(s)

	// 拆出数字与单位
	i := 0
	for i < len(s) && (unicode.IsDigit(rune(s[i])) || s[i] == '.') {
		i++
	}
	numPart, unit := strings.TrimSpace(s[:i]), strings.TrimSpace(s[i:])
	if numPart == "" {
		return 0, fmt.Errorf("缺少数字部分: %q", s)
	}
	n, err := strconv.ParseFloat(numPart, 64)
	if err != nil {
		return 0, fmt.Errorf("无法解析数字 %q: %w", numPart, err)
	}

	unit = strings.TrimSuffix(unit, "B")
	var mult float64
	switch unit {
	case "":
		mult = 1
	case "K", "KB", "KI", "KIB":
		mult = 1024
	case "M", "MB", "MI", "MIB":
		mult = 1024 * 1024
	case "G", "GB", "GI", "GIB":
		mult = 1024 * 1024 * 1024
	case "T", "TB", "TI", "TIB":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("未知单位 %q（支持 K/M/G/T，可带 B 后缀）", unit)
	}
	return int64(n * mult), nil
}

// parseSince 解析 "24h" / "7d" / "2w"，返回对应的 Unix 秒时间戳。
// 空串或 "0" 返回 0，表示不过滤。
func parseSince(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	d, err := parseHumanDuration(s)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("--since 必须是正的时间长度，收到 %q", s)
	}
	return time.Now().Add(-d).Unix(), nil
}
