<div align="center">
  <img src="static/zhishi.svg" width="88" alt="芝士读书">
  <h1>芝士读书 Web</h1>
  <p>浏览器里找书，文件保存在 NAS。</p>
</div>

基于 [qgming/zlib-app](https://github.com/qgming/zlib-app) 的独立 Web 移植版，沿用原项目图标与图书接口约定。后端用 Go 实现，网页和服务打包在同一个镜像中。支持桌面和手机浏览器、浅色与深色模式。

- 浏览热门、推荐和云端收藏，按书名、作者或 ISBN 搜索，可筛选语言和文件格式。
- 在「设置 → 服务域名」点「切换」，选择域名。NAS 匿名获取热门书单，检查通过才会切换，重启后仍保留选择。每个域名单独登录，切回时恢复之前的登录状态。已提交的下载沿用原域名和账号。
- 在「设置 → 下载目录」里选择已有文件夹，或填写相对路径创建子目录。留空表示使用挂载根目录。
- 在发现、搜索结果或收藏页点「选择」，逐本勾选或「全选」，再点「批量下载」。全选仅包括已加载的可下载图书。加载更多会保留勾选，再点全选即可包含新结果。队列已满时，未提交的书会保持选中。
- 在图书详情点「下载」，任务进入 NAS 队列后即可关闭网页。「下载」里可查看进度、文件名和失败原因。

支持文件直传的客户端可在单本和批量下载时选择「下载到手机」或「下载到 NAS」。选择手机时，文件经服务端直接传给手机，不占用 NAS 下载目录，也不会加入 NAS 队列。下载期间手机需要保持与服务端连接。

## Docker Compose 部署

镜像 `ghcr.io/ifsherlock/zlib-web:latest` 支持 Linux AMD64 和 ARM64。复制 [compose.yaml](compose.yaml) 和 [.env.example](.env.example) 到同一个目录，执行以下命令。

```sh
cp .env.example .env
chmod 600 .env
mkdir -p books data
id
```

编辑 `.env`，填入独立的随机访问密码，按实际目录和权限填写下列配置。

| 变量 | 含义 |
| --- | --- |
| `WEB_PASSWORD` | 必填，8 到 256 字节的网页访问密码。可用 `openssl rand -hex 24` 生成 |
| `BOOKS_DIR` | NAS 上的下载根目录，默认 `./books`，容器中为 `/downloads` |
| `STATE_DIR` | 单独的配置目录，默认 `./data`，容器中为 `/data` |
| `PUID`、`PGID` | 对上述目录有读写权限的用户和组编号，默认均为 1000 |
| `WEB_PORT` | 网页端口，默认 8787 |
| `ZLIB_HOST` | 初始服务域名，和内置域名一起供网页选择。只填写你信任的 HTTPS 主机名，不带协议、端口或路径 |

```sh
docker compose up -d
docker compose ps
```

访问 `http://NAS主机名:8787`，输入网页访问密码。打开「设置 → Z-Library 账号」登录自己的账号。更新镜像时再次运行 `docker compose up -d`。

例如将 `BOOKS_DIR` 设为 `/srv/books`，网页目录填 `文学/散文`，新任务就会写入 `/srv/books/文学/散文`。切换目录只影响之后创建的任务。同名文件自动编号，完整接收后再通过硬链接发布到目标目录，请使用支持硬链接的文件系统。

## 使用边界

- 面向个人使用。所有浏览器共享当前服务域名、各域名的登录状态、目录和下载队列。请部署在受信任的内网，跨网访问请使用 VPN 或配置 HTTPS 反向代理，保留原始 Host 并正确转发 X-Forwarded-Proto。
- 图书账号密码仅在登录时提交。会话与设置加密存放在配置目录的 `settings.bin` 中。网页切换域名无需改动配置文件。加密密钥绑定部署时的 `WEB_PASSWORD` 和 `ZLIB_HOST`。如需修改这两个环境变量，请先停服务并备份移走该文件，再重新登录、设置目录。封面由浏览器向图书服务加载。
- 队列串行执行，保留最近 120 项，单个任务上限 2 GiB、30 分钟。服务重启会清空队列并中断进行中的任务，已完成文件和保存的设置保留。
- 只下载有权获取的内容。此项目为非官方客户端，与 Z-Library 无隶属关系。接口、域名、下载权限和配额由上游决定。

## 源码与许可

使用 Go 1.26，`go test ./...` 运行测试，`go build .` 构建。推送到 `main` 后，[GitHub Actions](.github/workflows/image.yml) 运行测试并将双架构镜像发布到 GHCR，生成 `latest` 与 `sha-提交号` 标签。

上游参考版本为 [qgming/zlib-app@6ff7196](https://github.com/qgming/zlib-app/tree/6ff7196b047608fbd789b405b3c13c80d61b1533)，保留 [MIT 许可证](LICENSE) 和 [归属声明](NOTICE)。本仓库只包含 Web 版，未打包上游 Android SDK。
