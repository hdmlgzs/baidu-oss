# baidu-oss

把**百度网盘**的文件在 **阿里云 ECS** 上通过**内网**直传 **OSS**。

```
百度网盘 ──公网下行──▶ ECS 内存分片 ──OSS 内网上行──▶ OSS Bucket
        (dlink+Range)   (不落地)     (-internal endpoint)
```

* 全程**不写磁盘**，不需要为大文件预留 ECS 存储空间
* 上传侧自动使用 OSS **内网 endpoint**（同 region ECS 免公网流量费、延迟更低）
* **分片级断点续传**：中断后重跑只补未完成的分片
* **CRC64 端到端校验**，传输完整性可验证
* 单个静态二进制，`scp` 到 ECS 就能跑，无运行时依赖

---

## ⚠️ 必读：三个容易白忙一场的限制

在动手之前请先确认这三点，否则很可能跑起来才发现走不通。

### 1. 「内网」只对 OSS 上传侧成立

百度网盘的服务器在公网，**下载流量必然走公网**，这是无法改变的。
本工具能做的是让**上传侧**走内网：

| 链路段 | 走哪 | 是否计费 |
|---|---|---|
| 百度 → ECS | 公网下行 | ECS 的公网入方向流量，阿里云**不收费** |
| ECS → OSS | 内网（`-internal` endpoint） | **不产生流量费**，只有请求费和存储费 |

所以只要 bucket 和 ECS 在**同一 region**，上传这一半就是免费且低延迟的。
程序会自动探测 ECS 元数据并改写 endpoint（`use_internal_endpoint: auto`）。

### 2. 未过审应用只能访问 `/apps/<应用名>/`，且限 10 次/小时

百度开放平台的硬性限制：

* **目录范围**：未通过上线审核的应用，默认只能访问 `/apps/<你的应用名>/`
  （在网盘客户端里显示为「我的应用数据/<应用名>」）。访问其它目录会得到
  `errno=-7` / `20020`。请先把要转存的文件放进该目录，或提交应用上线审核。
* **调用频率**：未过审应用被限制为 **10 次/小时**，且最多 10 个授权用户。
  调试期建议把 `baidu.qps` 设成 `0.002`，否则很快撞上 `errno=20012`。
* 通过上线审核后，接口权限与配额改为白名单按需分配。

👉 用 `baidu-oss ls /apps/` 先确认能看到你的应用目录，再开始配任务。

### 3. 下载速度由授权账号的**会员等级**决定

百度官方 FAQ 原文：

> 下载速度与用户身份有关且与网盘全端保持一致，会员/超级会员可以享受更快的下载速度。

社区实测：

| 账号类型 | 经开放平台 dlink 下载的速度 |
|---|---|
| 普通用户 | 约几十 ~ 几百 KB/s |
| 超级会员 (SVIP) | 可达数十 MB/s |

**关键点：限速按账号而非按连接，多线程/多分片无法突破。**
所以本工具的并发主要用于「同时搬多个文件」，对单个大文件的速度没有帮助。

`baidu-oss doctor` 和 `baidu-oss auth login` 都会显示当前账号的会员类型并给出提示。

---

## 两种鉴权模式

工具支持两套完全不同的百度接入方式，用 `baidu.mode` 或 `--baidu-mode` 切换。
`mode` 留空时自动判定：配了 BDUSS（或存在 `cookie.json`）就用 bduss，否则用 oauth。

### 模式 A：`oauth` —— 官方开放平台（推荐）

合规、稳定、令牌可自动续期。代价是需要申请应用，且**未过审时只能访问
`/apps/<应用名>/` 目录、限 10 次/小时**（详见上文「必读」）。

```bash
baidu-oss auth login            # 设备码模式，适合无浏览器 ECS
baidu-oss auth login --mode code
```

### 模式 B：`bduss` —— 浏览器 Cookie（非官方）

复用浏览器登录态的 `BDUSS` Cookie，直接调用 pan.baidu.com 的网页接口。

**能做但 oauth 做不到的**：访问网盘**全盘**（不限 `/apps/`）、没有 10 次/小时的
接口配额、无需申请应用。

**必须知道的代价**：

| 风险 | 说明 |
|---|---|
| 违反服务条款 | 这属于绕过官方开放平台，账号可能被风控甚至封禁 |
| 凭证等价于密码 | `BDUSS` 泄漏 = 账号被盗，务必 0600 保存、绝不进版本库 |
| 无文档无 SLA | 接口路径来自社区逆向，百度调整后随时失效 |
| 会自然失效 | 浏览器退出登录 / 改密码 / 异地登录都会让 Cookie 立即作废 |
| 递归遍历更慢 | 网页版没有 `listall`，只能逐层列目录，文件多时请求次数明显更多 |

获取与录入：

```bash
# 1. 浏览器登录 https://pan.baidu.com
# 2. F12 → Application(应用) → Storage → Cookies → https://pan.baidu.com
# 3. 复制 BDUSS 的值（建议同时复制 STOKEN）
baidu-oss auth login --mode bduss
#    → 交互式粘贴，保存到 <配置目录>/cookie.json（权限 0600）
#    → 之后所有命令自动按 bduss 模式运行，无需再改配置

# 非交互方式（适合自动化）
echo "$BDUSS_VALUE" | baidu-oss auth login --mode bduss --bduss "$BDUSS_VALUE"
```

查看状态与验证：

```bash
baidu-oss auth status            # 显示打码后的凭证 + 服务端校验
baidu-oss doctor                 # 会额外提示合规风险与接口频率建议
baidu-oss ls /                   # bduss 模式下可列全盘
```

> 下载 UA 在 bduss 模式下默认是 `netdisk`（社区实践，网页通道用客户端 UA
> 限速档位更宽松）。若下载报 `errno=31326` 或异常慢，可在配置里换成完整
> PC 客户端 UA：`netdisk;11.12.3;PC;PC-Windows;10.0.19041;WindowsBaiduYunGuanJia`。

---

## 快速开始

### 1. 申请百度应用

到 <https://pan.baidu.com/union/console/applist> 创建应用，拿到 `AppKey` / `SecretKey`，
并确认已申请 `netdisk` 相关接口权限。

### 2. 构建

```bash
make build              # 构建到 bin/baidu-oss
make linux-amd64        # 交叉编译 ECS 用的 Linux 二进制（更常用）
```

把 `dist/baidu-oss-linux-amd64` 拷到 ECS：

```bash
scp dist/baidu-oss-linux-amd64 root@<ECS_IP>:/usr/local/bin/baidu-oss
ssh root@<ECS_IP> 'chmod +x /usr/local/bin/baidu-oss'
```

也可以直接用 `deploy/install.sh`（见下文「在 ECS 上部署」）。

### 3. 写配置

```bash
mkdir -p ~/.baidu-oss && cd ~/.baidu-oss
cp /path/to/config.example.yaml config.yaml
vi config.yaml          # 填 AppKey/SecretKey、OSS endpoint/bucket/AK
chmod 600 config.yaml
```

### 4. 授权网盘

```bash
baidu-oss auth login
```

默认走**设备码模式**，专为无浏览器的 ECS 设计：程序打印一个网址和验证码，
你在**手机或任意有浏览器的设备**上打开并确认，程序这边轮询等待，完成后令牌自动落盘。

```
━━━━━━ 百度网盘授权（设备码模式）━━━━━━

方式一：在浏览器打开下面的网址，并输入验证码
  网址:   https://openapi.baidu.com/device
  验证码: 8drp69hk

方式二：用手机扫码打开（百度 App / 微信扫码均可）
  https://openapi.baidu.com/device/qrcode/.../8drp69hk
```

也可以用授权码模式：`baidu-oss auth login --mode code`。

### 5. 体检

```bash
baidu-oss doctor           # 基础检查
baidu-oss doctor --deep    # 额外做一次真实的分片上传往返（写入并删除临时对象）
```

逐项检查配置、ECS 环境、内网连通性、bucket 权限、令牌有效性、账号会员类型、
状态目录可写性，并提示遗留的未完成分片上传。**跑长任务之前一定先执行这一步。**

`--deep` 尤其重要：`IsBucketExist` 这类只读探活通过，**并不代表**你能写入。
很多 RAM 策略只给了 `oss:PutObject` 而缺 `oss:AbortMultipartUpload`，
结果是任务失败后碎片既清不掉也删不掉、持续计费。`--deep` 会把
Initiate → UploadPart → Complete → Head → Delete 全跑一遍，把问题提前暴露。
没有权限时它会直接打印所需的最小 RAM 策略。

### 6. 开始转存

```bash
# 先干跑，看看会传哪些文件、生成什么对象键
baidu-oss cp -r /apps/MyApp/data oss://my-bucket/backup/ --dry-run

# 真正执行
baidu-oss cp -r /apps/MyApp/data oss://my-bucket/backup/
```

---

## 命令参考

```
baidu-oss auth login [--mode device|code] [--code XXX]   授权网盘账号
baidu-oss auth status                                    查看令牌与账号状态
baidu-oss auth refresh                                   手动刷新 access_token
baidu-oss auth logout                                    删除本地令牌
baidu-oss auth url [--mode device|code]                  只打印授权网址

baidu-oss ls [路径] [-r] [-l] [--json] [--limit N]        列出网盘目录
baidu-oss quota [--json]                                 查看容量与会员类型

baidu-oss cp <网盘路径> <oss://bucket/前缀> [flags]        转存文件或目录
baidu-oss sync <网盘目录> <oss://bucket/前缀> [--since 24h] 增量同步

baidu-oss doctor                                         环境与配置体检
baidu-oss resume list [--remote]                         查看断点续传状态
baidu-oss resume clean [--all] [--older-than 7d]         清理未完成的分片上传
baidu-oss resume ledger [--compact]                      查看/整理完成账本
baidu-oss version                                        版本与生效配置
```

### 目标地址的语义

与 `ossutil` / `aws s3 cp` 保持一致：

| 命令 | 结果对象键 |
|---|---|
| `cp /apps/App/a.zip oss://bk/backup/` | `backup/a.zip` |
| `cp /apps/App/a.zip oss://bk/backup/b.zip` | `backup/b.zip`（单文件重命名） |
| `cp -r /apps/App/d oss://bk/backup/` | `backup/<d 里的相对路径>` |

⚠️ 递归模式拷的是**目录内容**，不含 `d` 本身这一层。
要得到 `backup/d/...`，请写 `oss://bk/backup/d/`。

### 常用 flags

| flag | 说明 |
|---|---|
| `-r, --recursive` | 递归处理目录 |
| `--dry-run` | 只打印计划，不实际传输 |
| `-j, --jobs N` | 并发文件数（覆盖配置） |
| `--part-concurrency N` | 单文件内并发分片数 |
| `--part-size N` | 分片大小(MB) |
| `--network internal\|public\|auto` | 强制内网/公网/自动 |
| `--overwrite` | 强制重传，忽略已存在检查 |
| `--include / --exclude` | glob 过滤，可重复 |
| `--min-size / --max-size` | 按大小过滤，如 `10MB` |
| `--verify-crc` | 传输后校验 CRC64 |
| `--abort-on-error` | 首个错误即终止（默认跑完其余文件） |
| `--since 24h` | 仅 `sync`：只处理最近修改的文件 |
| `--no-progress` | 关闭进度输出（写日志/CI 时建议开） |

### 增量同步

```bash
# 让 OSS 追上网盘（只增不删）
baidu-oss sync /apps/MyApp/data oss://my-bucket/backup/

# 只同步近 48 小时变更的文件
baidu-oss sync /apps/MyApp/data oss://my-bucket/backup/ --since 48h
```

判断「未变化」的依据是源文件指纹（`fs_id + size + mtime + 云端md5`），记录在
`state/ledger.jsonl`；账本没命中时退化为 `HEAD` 请求比对对象大小。

> 本命令**只增不删** —— 网盘里删掉的文件不会从 OSS 删除。这是刻意设计，
> 单向转存工具做级联删除风险太高。

---

## 断点续传与成本控制

### 续传怎么工作

每个对象一个状态文件（`state/uploads/<sha1>.json`），记录 `upload_id` 和已完成分片的
`part_number` / `ETag` / `CRC64`。**每传完一片就落盘**，所以进程被 kill、ECS 重启、
网络断开都不丢进度。

重跑同一条命令时：

1. 读本地会话，校验源文件指纹与分片大小是否仍然匹配（源文件变了就作废重来）
2. 用 `ListParts` 与 OSS 侧**对账**，只认双方都确认的分片
3. 只补传缺失的分片
4. `CompleteMultipartUpload` 提交，然后删除本地会话

### 💰 未完成的分片上传是**照常计费**的

这是最容易产生意外账单的地方：分片上传进行中时，已上传的分片以「未完成的分片上传」
形式存在于 OSS，**在对象列表里看不到**，但**照常占用存储并计费**。

正常流程下任务成功会自动清理。但如果任务被彻底放弃、或源文件变化导致会话作废，
就要手动清理：

```bash
baidu-oss resume list --remote     # 看本地会话 + OSS 侧未完成分片
baidu-oss resume clean             # 清理本地有记录的
baidu-oss resume clean --all       # 连本地无记录的孤儿碎片一起清理
baidu-oss resume clean --older-than 7d --dry-run   # 先看看会清哪些
```

`baidu-oss doctor` 也会主动检查并提示。

> 建议同时在 OSS 控制台给 bucket 配一条**生命周期规则**，
> 自动删除 N 天前未完成的分片上传，作为最后一道保险。

### 内存占用

峰值内存 ≈ `part_size_mb × concurrency × part_concurrency`。
默认 `16 × 3 × 4 = 192MB`。小内存 ECS 请调低，`doctor` 会在预算超过 2GB 时告警。

---

## 在 ECS 上部署

### 方式一：install.sh + systemd

```bash
# 在本机构建并安装到 ECS（需要能 ssh 过去）
./deploy/install.sh root@<ECS_IP>

# 或直接在 ECS 上执行
./deploy/install.sh --local
```

安装内容：二进制到 `/usr/local/bin/baidu-oss`、配置到 `/etc/baidu-oss/config.yaml`、
systemd 单元 `baidu-oss-sync.service` + 定时器 `baidu-oss-sync.timer`。

```bash
systemctl status baidu-oss-sync.timer
journalctl -u baidu-oss-sync -f
```

### 方式二：crontab

```cron
# 每天 03:30 增量同步近 2 天的变更
30 3 * * * /usr/local/bin/baidu-oss sync /apps/MyApp/data oss://my-bucket/backup/ \
           --since 48h --no-progress --log-format json \
           >> /var/log/baidu-oss.log 2>&1
```

`deploy/crontab.example` 里有可直接粘贴的版本。

### 方式三：Docker

```bash
make docker
docker run --rm \
  -v $HOME/.baidu-oss:/root/.baidu-oss \
  baidu-oss:latest doctor
```

> ⚠️ 容器里访问不到 ECS 元数据服务（`100.100.100.200`）时，`auto` 策略会退回公网
> endpoint。容器场景建议显式指定 `--network internal` 或在配置里写死内网地址。

### RAM 权限最小集

给这个 AccessKey 授予的 RAM 策略至少需要：

```json
{
  "Version": "1",
  "Statement": [{
    "Effect": "Allow",
    "Action": [
      "oss:PutObject",
      "oss:GetObject",
      "oss:AbortMultipartUpload",
      "oss:ListMultipartUploads",
      "oss:ListParts",
      "oss:GetBucketInfo"
    ],
    "Resource": ["acs:oss:*:*:your-bucket-name", "acs:oss:*:*:your-bucket-name/*"]
  }]
}
```

其中 `ListMultipartUploads` / `ListParts` 用于断点续传对账和 `resume` 命令，
`GetBucketInfo` 用于 `doctor` 探活。

---

## 故障排查

### 错误码速查

工具会把 errno 翻译成带处置建议的中文提示，下面是常见项：

| errno | 含义 | 怎么办 |
|---|---|---|
| `-6` | 身份验证失败 | `auth status` 检查令牌，必要时 `auth login` |
| `20016` / `31045` | access_token 过期/无效 | 程序会自动刷新；持续失败则重新登录 |
| `20017` | 用户已撤销授权 | 刷新无用，必须 `auth login` |
| `-7` / `20020` | 无权访问 / 路径不在允许范围 | 路径必须在 `/apps/<应用名>/` 下 |
| `20011` | 应用未过审 | 仅前 10 个授权用户可用；提交上线审核 |
| `20012` / `31034` | 触发限流 | 调低 `baidu.qps` 和 `transfer.concurrency` |
| `20013` | 无接口权限 | 在控制台申请 netdisk 接口权限 |
| `31326` | 命中防盗链 | `user_agent` 必须是 `pan.baidu.com` |
| `31360` | dlink 过期 | 程序自动重取（dlink 有效期 8 小时） |
| `31362` | dlink 签名错误 | 不要截断/改写 dlink；确认 `append_token_to_dlink: true` |
| `9013` | 账号触发风控 | 降低频率或换账号 |

### 内网连不上 / 超时

内网 endpoint **只能从同 region 的 ECS 内部访问**。如果你在本地或其它 region 运行：

```bash
baidu-oss doctor --network public     # 或配置 use_internal_endpoint: "false"
```

`doctor` 会明确告诉你 endpoint 是怎么选出来的、为什么。

### 速度远低于预期

先跑 `baidu-oss quota` 看会员类型。如果是普通用户，那就是账号级限速，
调并发没有用（详见开头「必读」第 3 点）。

### 数据完整性

百度 API 返回的 `md5` **不能**用来校验 —— 官方 FAQ 明确说明接口 md5 与下载文件
实算 md5 可能不一致（分片上传的大文件是各分片 MD5 的再哈希）。

正确的做法是开启 `verify_crc64`：工具在传输过程中对每个分片实算 CRC64-ECMA，
按序用 `CRC64Combine` 合并出整对象 CRC，再与 OSS 对象的
`X-Oss-Hash-Crc64ecma` 比对。同时 OSS SDK 自身也对每个分片做 CRC 校验。

---

## 项目结构

```
.
├── main.go                     入口
├── config.example.yaml         配置模板（含完整注释与环境变量对照表）
├── Makefile                    构建 / 测试 / 交叉编译 / Docker
├── deploy/
│   ├── install.sh              构建并安装到 ECS（含 systemd）
│   ├── baidu-oss-sync.service  systemd 服务单元
│   ├── baidu-oss-sync.timer    systemd 定时器
│   └── crontab.example         crontab 示例
├── Dockerfile                  多阶段构建，产物为静态二进制
└── internal/
    ├── cli/                    命令行：auth/ls/cp/sync/quota/doctor/resume
    ├── config/                 配置加载（YAML + 环境变量覆盖）
    ├── baidu/                  百度网盘开放平台
    │   ├── oauth.go            设备码 / 授权码 / 刷新
    │   ├── client.go           list / listall / filemetas / uinfo / quota
    │   ├── download.go         dlink 下载、Range 探测、限速、错误体识别
    │   ├── errors.go           errno 分类与处置建议
    │   └── types.go            API 响应结构（含 request_id 数字/字符串兼容）
    ├── ossx/                   阿里云 OSS
    │   ├── endpoint.go         内网 endpoint 推导
    │   ├── client.go           客户端工厂、错误翻译、Ping
    │   └── uploader.go         流式分片上传、并发、断点续传、CRC64 校验
    ├── meta/                   ECS 元数据探测（region 自动识别）
    ├── state/                  续传会话（JSON）+ 完成账本（JSONL）
    ├── retry/                  指数退避重试，区分可重试/不可重试
    └── transfer/               编排：遍历、过滤、对象键映射、并发调度
```

### 设计要点

* **数据源抽象成 `ossx.PartSource` 接口**（`CanRandomRead` / `ReadPart` / `OpenStream`），
  上传器不关心字节来自哪里。这让核心流水线可以在**没有任何真实凭证**的情况下
  被完整测试。
* **Range 支持是实测出来的，不是假设的**。百度文档说支持 Range 但没承诺一定返回
  206，所以 `Probe()` 会先发一个 1KB 探测请求；不支持时自动降级为单流顺序上传。
* **错误分类驱动重试**。只有明确的 4xx 客户端错误才判定为不可重试，其余一律按
  瞬时错误处理 —— 长时间传输任务里网络抖动的形态太多，宁可多试几次也不要因为
  一个没预料到的错误形态就放弃几 GB 的进度。
* **`refresh_token` 串行化刷新**。百度文档明确 refresh_token 单次有效、刷新失败
  即作废，并发刷新会互相作废，所以刷新全程加锁 + 落盘。

---

## 开发

```bash
make build          # 构建
make test           # 单元测试
make race           # 带竞态检测的测试
make vet            # go vet
make cover          # 覆盖率报告
make linux-amd64    # 交叉编译 Linux amd64
make dist           # 编译 linux amd64/arm64 + darwin arm64
```

测试**不需要任何真实凭证**：

* `internal/ossx/fakeoss_test.go` 是跑在 `httptest` 上的内存版 OSS，
  实现了分片上传/列举/合并/取消，用来端到端验证流水线、断点续传和 CRC 校验。
  用 `oss.ForcePathStyle(true)` 让 SDK 直接打到本地端口。
* `internal/baidu/download_test.go` 伪造了 dlink 下载服务器，复刻了百度的真实行为：
  UA 强校验、token 拼接、Range 支持与否、302 跳转、以及最阴险的
  「HTTP 200 + JSON 错误体」。

构建缓存默认放在仓库内的 `.gopath/`（已在 `.gitignore` 中），这样在受限环境里
也能构建；想用系统默认的 `~/go`，加 `make HERMETIC=0 ...`。

---

## 许可

内部工具，未附加许可证。使用前请确认符合
[百度网盘开放平台服务协议](https://pan.baidu.com/union/doc/) 与阿里云 OSS 的相关条款。
