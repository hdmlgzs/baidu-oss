package cli

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/hdmlgzs/baidu-oss/internal/baidu"
	"github.com/hdmlgzs/baidu-oss/internal/transfer"
)

func newDuCmd() *cobra.Command {
	var (
		depth   int
		asJSON  bool
		topN    int
		byFiles bool
	)

	cmd := &cobra.Command{
		Use:   "du [网盘路径]",
		Short: "统计网盘目录占用（规划转存批量用）",
		Long: `递归统计目录大小与文件数，用于规划"先从哪个目录开始搬"。

之所以需要它：网盘 API 里目录的 size 字段恒为 0，只有逐个文件累加才知道
真实体积。搬 13TB 之前先摸清各目录规模，才能挑出合适的批次 ——
一次性搬最大的目录，出了问题代价最高。

示例：
  baidu-oss du /                      # 列出根目录下每个子目录的规模（最常用）
  baidu-oss du "/2023城市设计"          # 统计单个目录
  baidu-oss du / --depth 2 --top 20   # 展开两层，只看最大的 20 项

⚠️ 统计需要递归遍历，目录越大请求越多。bduss 模式下没有 listall 接口，
   只能逐层 BFS，大目录可能要跑一两分钟。`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := rootApp
			ctx := cmd.Context()

			target := "/"
			if len(args) == 1 {
				target = args[0]
			}

			bd, err := a.newBaiduClient(ctx, true)
			if err != nil {
				return err
			}

			// 先判断目标是文件还是目录
			entry, err := bd.Stat(ctx, target)
			if err != nil {
				return err
			}
			if !entry.IsDirectory() {
				fmt.Fprintf(os.Stdout, "%s\t%s\n",
					transfer.HumanBytes(entry.Size), target)
				return nil
			}

			rows, err := measureDir(ctx, bd, target, depth)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				fmt.Fprintln(os.Stdout, "（空目录）")
				return nil
			}

			sort.Slice(rows, func(i, j int) bool {
				if byFiles {
					return rows[i].Files > rows[j].Files
				}
				return rows[i].Bytes > rows[j].Bytes
			})
			if topN > 0 && len(rows) > topN {
				rows = rows[:topN]
			}

			if asJSON {
				return writeJSON(rows)
			}

			var total int64
			var totalFiles int64
			for _, r := range rows {
				total += r.Bytes
				totalFiles += r.Files
			}
			w := newTabWriter()
			fmt.Fprintln(w, "大小\t文件数\t路径")
			for _, r := range rows {
				fmt.Fprintf(w, "%s\t%d\t%s\n", transfer.HumanBytes(r.Bytes), r.Files, r.Path)
			}
			w.Flush()
			fmt.Fprintf(os.Stdout, "\n合计 %s，%d 个文件（%d 项）\n",
				transfer.HumanBytes(total), totalFiles, len(rows))
			return nil
		},
	}

	cmd.Flags().IntVar(&depth, "depth", 1, "展开深度（1 = 只看指定目录的直接子项）")
	cmd.Flags().IntVar(&topN, "top", 0, "只显示前 N 项（0 = 全部）")
	cmd.Flags().BoolVar(&byFiles, "by-files", false, "按文件数而不是体积排序")
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 输出")
	return cmd
}

// duRow 是一行统计结果。
type duRow struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
	Files int64  `json:"files"`
}

// measureDir 统计 dir 下各子项的规模。
//
// depth=1 时只列直接子目录的汇总；depth>1 时按该层级分组累加。
func measureDir(ctx context.Context, bd *baidu.Client, dir string, depth int) ([]duRow, error) {
	if depth < 1 {
		depth = 1
	}
	root := strings.TrimSuffix(baidu.NormalizePath(dir), "/")
	if root == "" {
		root = "/"
	}
	prefix := root
	if prefix != "/" {
		prefix += "/"
	}

	// group 把文件路径归到第 depth 层的祖先目录
	group := func(p string) string {
		rel := strings.TrimPrefix(p, prefix)
		if rel == p { // 不在前缀下
			rel = strings.TrimPrefix(p, "/")
		}
		parts := strings.Split(rel, "/")
		if len(parts) <= depth {
			// 文件直接位于该层或更浅，归到它实际所在的目录
			if len(parts) > 1 {
				return prefix + strings.Join(parts[:len(parts)-1], "/")
			}
			return root
		}
		return prefix + strings.Join(parts[:depth], "/")
	}

	var (
		mu  sync.Mutex
		acc = map[string]*duRow{}
	)
	err := bd.Walk(ctx, dir, baidu.WalkOptions{
		UseListAll:  true, // 支持 listall 时会自动用；不支持则自动回退 BFS
		IncludeDirs: false,
		Order:       baidu.OrderName,
	}, func(e baidu.FileEntry) error {
		g := group(e.Path)
		mu.Lock()
		r, ok := acc[g]
		if !ok {
			r = &duRow{Path: g}
			acc[g] = r
		}
		r.Bytes += e.Size
		r.Files++
		mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]duRow, 0, len(acc))
	for _, r := range acc {
		out = append(out, *r)
	}
	return out, nil
}
