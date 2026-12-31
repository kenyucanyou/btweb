# btweb

一个用 Go 写的**单进程 BT 下载器 + 网页文件管理器**：浏览器里粘贴 magnet 链接就能下载，页面实时显示进度、速率、连接数和**磁盘剩余空间**，还能直接浏览 / 下载 / 删除下载目录里的文件。

整个程序就一个可执行文件 + 一个 `config.json`，不需要数据库、不需要前端构建、不需要反向代理。

面向个人用户。

- 登陆界面
<img width="531" height="297" alt="image" src="https://github.com/user-attachments/assets/efa20c54-8fae-45a3-9f2a-47fdd2b80d2e" />

- 下载界面
<img width="946" height="363" alt="image" src="https://github.com/user-attachments/assets/826bbf26-11b6-40ec-9220-f13a5730f526" />

---

## 功能特性

**BT 引擎**

- 基于 [`github.com/anacrolix/torrent`](https://github.com/anacrolix/torrent)，默认开启 **DHT / Tracker / PEX**
- 支持 magnet 链接直接添加，**可一次粘贴多条**（每行一条）
- **断点续传**：任务列表、元数据、分片完成度全部持久化，重启后继续下
- 下载完成后**继续做种**（`Seed = true`）
- 可选**全局上下行限速**（KB/s）
- 可选 UPnP 端口映射；可固定 BT 监听端口

**网页面板**

- 配置简单，通过跟btweb程序同文件夹下的 **config.json** 文件来配置
- 登录鉴权（Cookie 会话，7 天有效）
- 每秒刷新的实时状态：进度条、已下/总大小、↓/↑ 速率、已连接 Peer 数、种子数、状态标签
- 顶栏常驻显示**磁盘剩余空间 / 总量 / 使用率**（进度条）
- 浅色界面（柔和灰蓝底，不刺眼）

**文件管理**

- 浏览下载目录（面包屑导航，列出大小和修改时间）
- 单文件下载（`http.ServeContent`，支持 Range 断点下载，适合大文件）
- 删除文件 / 目录（递归）
- 移除任务时可勾选「**同时删除文件**」，自动清掉 `.part` 残留和空目录
- 所有路径都做归一化校验，`..` 无法逃出下载目录；不展示符号链接

---

## 目录结构

运行后的目录如下（`config.json` 在哪里，`.btweb/` 和 `data/` 就在哪里）：

```
btweb(.exe)              可执行文件
config.json              配置文件（首次运行自动生成）
.btweb/                  状态目录（不要手动修改）
  tasks.json               任务列表（magnet、名称、ID、添加时间）
  meta/<hash>.torrent      缓存下来的元数据，重启后不用再抓
  pieces/.torrent.bolt.db  分片完成度数据库（断点续传用）
data/                    下载目录（storage_dir）
  <种子名>/...              下载内容
  xxx.mkv.part             未完成的文件（下载完成会自动改名去掉 .part）
```

---

## 快速开始

### 1. 准备源码

```
main.go
disk_unix.go     // 磁盘空间：Linux / macOS / BSD
disk_windows.go  // 磁盘空间：Windows
go.mod
go.sum
```

> 需要 **Go 1.26.12 或更高版本**（`anacrolix/torrent v1.66.2` 的要求）。Go 1.21+ 默认 `GOTOOLCHAIN=auto`，版本不够时会自动下载新版工具链。

拉依赖：进入main.go文件所在的目录

```bash逐行执行
go mod init btweb
go get github.com/anacrolix/torrent@v1.66.2
go get golang.org/x/time/rate
go mod tidy
```

### 2. 编译

| 目标 | 命令 |
|---|---|
| Windows（本机） | `set CGO_ENABLED=0` 然后 `go build -trimpath -ldflags "-s -w" -o btweb.exe .` |
| Linux（本机） | `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o btweb .` |
| Windows → Linux | `$env:GOOS="linux"; $env:GOARCH="amd64"; $env:CGO_ENABLED="0"; go build -trimpath -ldflags "-s -w" -o btweb .` |
| Linux → Windows | `CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o btweb.exe .` |

- `CGO_ENABLED=0` 得到静态链接二进制，换台机器照样跑。
- ARM 服务器 / 树莓派 / Windows ARM 把 `GOARCH` 换成 `arm64`。
- PowerShell 里设过的 `$env:GOOS` 等在当前窗口持续生效，切回本平台编译前记得 `Remove-Item Env:GOOS, Env:GOARCH`。

### 3. 运行

```bash
./btweb                                  # 读当前目录的 config.json
./btweb -config /opt/btweb/config.json   # 指定配置路径
```

- **首次运行没有 `config.json` 时会自动生成一份**（含随机密码），用户名和密码会打印在控制台，请立刻记下并改成自己的。
- 启动后控制台会打印 Web 地址、下载目录、BT 监听端口。
- 浏览器打开 `http://127.0.0.1:8090/`，用打印出来的用户名/密码登录。

---

## 配置文件 `config.json`

```jsonc
{
  "listen": ":8090",               // Web 监听地址；":8090"=所有网卡，只给本机用写 "127.0.0.1:8090"
  "username": "admin",             // 登录用户名
  "password": "123",               // 登录密码（长期运行务必改掉）[第一次运行自动生成随机密码]
  "storage_dir": "./data",         // 下载落盘目录，相对路径按「配置文件所在目录」解析
  "download_limit_kb": 0,          // 下载限速，单位 KB/s，0 = 不限速
  "upload_limit_kb": 0,            // 上传限速，单位 KB/s，0 = 不限速
  "bt_port": 0,                    // BT 监听端口，0 = 随机；固定端口更利于连上 Peer
  "upnp": false                    // 是否尝试 UPnP 端口映射（容器/服务器建议 false）
}
```

| 字段 | 必填 | 默认 | 说明 |
|---|---|---|---|
| `listen` | 否 | `":8090"` | Web 服务监听地址 |
| `username` | 否 | `"admin"` | 登录用户名 |
| `password` | 是 | — | 登录密码，不能为空 |
| `storage_dir` | 否 | `"./data"` | 下载目录，相对路径按配置文件所在目录解析 |
| `download_limit_kb` | 否 | `0` | 下载限速（KB/s），0 不限 |
| `upload_limit_kb` | 否 | `0` | 上传限速（KB/s），0 不限 |
| `bt_port` | 否 | `0` | BT 监听端口，0 随机 |
| `upnp` | 否 | `false` | 是否启用 UPnP 端口映射 |

- 建议把 `bt_port` 设成一个 **固定值**（如 `42069`），防火墙开放端口下载会快一些。
- 改完配置**需要重启程序**生效。

---

## 使用说明

### 添加下载

在顶部输入框粘贴 `magnet:?xt=urn:btih:...`，支持多行批量添加 → 点「添加下载」。

- 刚添加时状态是「**获取元数据…**」，拿到元数据后自动变成「下载中」并开始下载。
- 同一 infohash 重复添加不会产生重复任务。

### 任务列表

每个任务显示：

| 位置 | 含义 |
|---|---|
| 名称 | 种子名（元数据未到时显示 magnet 里的 `dn` 或 infohash） |
| 状态标签 | 获取元数据… / 下载中 / 做种中 / 已完成 |
| 进度条 + 百分比 | 已完成 / 总大小 |
| `↓ ↑` | 实时下载 / 上传速率 |
| `连接 N（种子 M）` | 当前已连接 Peer 数，其中做种者数量 |
| `N 个文件` | 种子内文件数 |
| ☑ 同时删除文件 | 勾上后移除任务会一并删除磁盘文件 |
| 移除 | 移除任务（默认保留文件） |

### 文件

切到「文件」标签页可浏览下载目录：

- 点文件夹进入，点面包屑返回，点「刷新」重新列目录
- 点文件名下载（走 `/dl/` 路径，支持断点续传下载大文件）
- 点「删除」删除文件或整个目录（会二次确认）
- 正在下载的文件在磁盘上是 `xxx.part`，下载完成后自动去掉 `.part`

### 删除任务和删除文件的区别

- **移除（不勾选）**：只把任务从列表里去掉，已下载的文件留在 `data/` 里，可以在「文件」里继续下载或删除。
- **移除（勾选同时删除文件）**：`t.Drop()` 后删除该任务的所有文件（含 `.part`）并清理空目录。

> 正在下载的任务如果直接从「文件」页删了文件，引擎会报错，建议先移除任务再删文件。

---

## 端口与网络

| 端口 | 用途 | 是否需要公网 |
|---|---|---|
| `listen`（默认 8090） | 网页面板 | 局域网/本机即可，**不建议直接暴露公网** |
| `bt_port`（默认随机） | BT 的 TCP + UDP 监听 | 想提高连通性可以映射/放行 |

- Windows 首次运行防火墙弹窗要点「允许」，否则 DHT/Peer 连接不通。
- Linux：`sudo ufw allow 8090/tcp`；固定 `bt_port` 后记得同时放行 TCP 和 UDP。
- 建议把 `bt_port` 设成一个固定值（如 `42069`），并在路由器上做端口映射，下载会明显快一些。

---

## 常见问题（FAQ）

**Q：顶栏显示「磁盘: 不可用」？**
A：`syscall.Statfs` 只在 Unix 上存在；Windows 走 `disk_windows.go` 的 `GetDiskFreeSpaceExW`。如果报错，检查 `storage_dir` 是否存在、是否有权限。两个 `disk_*.go` 文件必须都在，缺一个会编译失败。

**Q：忘了密码怎么办？**
A：打开 `config.json` 改 `password`，重启即可（密码是明文存的，注意文件权限）。

**Q：看到 `xxx.part` 是什么？**
A：anacrolix 默认用 part 文件写未完成数据，完成并校验通过后自动改成正式文件名。

**Q：支持多用户 / 多任务分账号吗？**
A：不支持，只有一个用户名密码。它定位是个人自用的小工具。

---

## 技术栈

| 部分 | 实现 |
|---|---|
| 语言 | Go 1.26.12+ |
| BT 引擎 | `github.com/anacrolix/torrent v1.66.2`（DHT / Tracker / PEX / 续传 / 限速） |
| 限速 | `golang.org/x/time/rate` |
| Web | `net/http`（Go 1.22+ 路由模式）、`html/template` 不需要（页面是内嵌字符串） |
| 鉴权 | Cookie 会话（`crypto/rand` 生成 token、`crypto/subtle` 常数时间比较） |
| 磁盘空间 | Unix：`syscall.Statfs`；Windows：`GetDiskFreeSpaceExW` |
| 持久化 | 纯 JSON 文件（`tasks.json`）+ metainfo 缓存 + bolt 完成度数据库 |
| 前端 | 原生 HTML/CSS/JS，无框架、无构建步骤 |

---

## 安全建议

- **不要把 8090 端口直接暴露到公网**。默认是 HTTP 明文 + 单密码，公网请套 Nginx/Caddy 做 HTTPS，或只监听 `127.0.0.1` 再用 SSH 隧道访问。
- `config.json` 里的密码是明文，建议把文件权限设为仅本人可读（Linux 上 `chmod 600 config.json`）。
- 服务以**普通用户**运行，别用 root/管理员；下载目录只给它需要的路径。
- 已做的基本防护：Cookie `HttpOnly` + `SameSite=Lax`、路径穿越过滤（`path.Clean` 归一化 + 目录前缀校验）、不展示/不下载符号链接、删除操作不能命中下载根目录。

---

## 免责声明

本项目仅供学习与个人使用。请遵守你所在地区的法律法规，不要下载或分享侵权、违法内容。
