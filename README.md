# berth

讓 AI agent 透過 MCP 把一個專案（前端、後端、資料庫）部署成本機 Docker 上的 container。
build 的判斷沿用 Zeabur 開源的 [zbpack](https://github.com/zeabur/zbpack)（MPL-2.0），以函式庫方式引用、未修改其原始碼。

## 架構

```
AI（Claude Code / Claude Desktop）
  │ MCP（stdio）
  ▼
bin/berth-mcp ── docker CLI ──► 本機 Docker（OrbStack）
  │                                  ├─ berth-<project>  專案私有網路
  └─ bin/zbpack-json（zbpack）        ├─ <project>--<service> 服務 container
                                     ├─ berth-traefik    反向代理（127.0.0.1:80）
                                     └─ volume              資料庫資料
```

- 服務網址：`http://<service>.<project>.localhost`
- 經過 proxy 打開的網頁，分頁標題前面會加上 `[berth] `，和正式站的分頁分得出來。做法是 Traefik 的 local plugin（`internal/titleprefix`）在 `</head>` 前插入一小段 script，app 之後用 JS 改標題也會保留前綴；API、靜態檔、壓縮過的回應和 websocket 都不動。用環境變數 `BERTH_TITLE_PREFIX` 換前綴，設成空字串就關掉；已在跑的服務要 redeploy 才會套用
- 同專案的服務用服務名稱互連，例如 `postgres://...@postgres:5432/...`
- 狀態記在 Docker 上（環境變數在 container 設定裡，其餘在 label、volume 上）。唯一的例外是公開到網路的服務（`expose_service`），記在 `~/.berth/public.json`：label 在 container 建立後就改不了，而公開不應該重啟服務
- 每次 build 用的 Dockerfile 存在 `~/.berth/<project>/<service>.Dockerfile`
- build 時會在 image 上記錄來源（路徑、檔案指紋、git commit、build 時間、`build_env`），所以能看出程式碼是否比部署的版本新，也能照原設定重新部署

## MCP 工具

| 工具 | 作用 |
|---|---|
| `analyze_project` | 找出服務、判斷前後端、需要的資料庫、讀了哪些環境變數（標出 build 時變數） |
| `create_database` | 起 postgres / mysql / redis / mongodb，產生密碼、等到可連線，回傳 `DATABASE_URL` 等 |
| `build_service` | 依序使用：傳入的 Dockerfile → 專案自己的 Dockerfile → zbpack 產生的。失敗時回傳 log 讓 agent 修 |
| `run_service` | 起 container、接上 Traefik、做 HTTP health check，回傳網址與 log。重新部署時，沒傳的設定（環境變數、port、health 路徑、volume）沿用上一個 container；可用 `env_file` 從檔案讀值、`unset_env` 刪變數、`volumes` 掛持久目錄 |
| `redeploy_service` | 程式碼改了之後用：照部署版本記錄的路徑、Dockerfile、`build_env` 重新 build，再重建 container（設定全部沿用）。build 失敗時原本的 container 不動。`get_status` 的 `source.state` 是 `changed` 時就是有東西要部署 |
| `stop_service` / `start_service` | 暫停 / 恢復服務或整個專案，container 和設定都保留 |
| `get_logs` / `get_status` | 查 log、查狀態（公開的服務會多 `internet_url` 和 `access`） |
| `setup_tunnel` | 建立（或找到）共用的 Cloudflare Tunnel「berth」，跑 `berth-cloudflared` container |
| `expose_service` | 把服務公開成 `https://<host>`：tunnel 路由、DNS、Cloudflare Access 應用一次設好。host 和誰能登入都要使用者確認；前端呼叫的後端預設掛在前端網址底下的 `/_berth/<服務名稱>` 一起公開，並自動用公開網址重 build 前端 |
| `unexpose_service` | 取消公開，Cloudflare 上建的東西全部刪掉；前端會用本機網址重 build 回來 |
| `destroy` | 移除服務或整個專案的 container、image、網路（公開到網路的服務先取消公開），並清掉沒在用的 build cache（BuildKit 無法區分是哪個專案的 cache，所以會清掉所有專案沒在用的 cache，其他專案下次 build 會慢一點）；資料庫資料和存下來的 Dockerfile 預設保留（`remove_data=true` 才刪）。只剩殘留物（例如只剩 volume）的專案也清得掉 |

## 安裝

需要 Docker（OrbStack 或 Docker Desktop）和 git。

### 安裝打包好的版本（不用裝 Go）

從 [GitHub Releases](https://github.com/ZeoXer/berth/releases) 下載最新版，`berth`、`berth-mcp`、`zbpack-json` 三個執行檔會放在同一個資料夾（`berth-mcp` 在自己旁邊找 `zbpack-json`）。

```powershell
# Windows（PowerShell）：裝到 %LOCALAPPDATA%\berth，並加進 PATH
irm https://raw.githubusercontent.com/ZeoXer/berth/main/install.ps1 | iex
```

```bash
# macOS / Linux：裝到 ~/.local/bin
curl -fsSL https://raw.githubusercontent.com/ZeoXer/berth/main/install.sh | sh
```

安裝完會跑 `berth-mcp -check`，確認找得到 Docker 和 `zbpack-json`。之後更新用 `berth update`（`--check` 只看有沒有新版），更新完要重新連線 MCP（Claude Code 裡打 `/mcp`）。設定 MCP 見下面「接到 Claude Code」，路徑換成安裝的位置。

發新版：推一個 `v` 開頭的 tag（例如 `git tag v0.1.0 && git push origin v0.1.0`），GitHub Actions 會跑測試、用 `scripts/release.sh` 打包各平台，發佈成 release。

Windows 注意：
- 用 Docker Desktop（WSL2 backend）。proxy 佔 `127.0.0.1:80`，被 IIS 等佔走時設環境變數 `BERTH_HTTP_PORT`（例如 `8080`）
- `*.localhost` 網址在 Chrome、Edge 可以直接開
- Cloudflare token 存在 Windows 認證管理員（`berth token set`）
- 狀態放在 `%USERPROFILE%\.berth`

### 從原始碼編譯

需要 Go 1.26 以上。

```bash
git clone https://github.com/ZeoXer/berth.git && cd berth

# 1. MCP server 與 CLI
go mod tidy && go build -o bin/berth-mcp ./cmd/berth-mcp && go build -o bin/berth ./cmd/berth

# 2. zbpack helper（獨立 module，第一次會下載 zbpack、BuildKit 等依賴，需要幾分鐘）
(cd tools/zbpack-json && go get github.com/zeabur/zbpack@latest && go mod tidy && go build -o ../../bin/zbpack-json .)

# 3. 檢查與測試
bin/berth-mcp -check
go test ./...

# 4. 端對端測試（需要 Docker；實際部署 examples/guestbook 成專案 e2e-guestbook，
#    驗證重新部署沿用設定、stop/start、destroy，跑完自動清掉，約 2～3 分鐘）
python3 -I scripts/e2e/e2e.py            # --keep 保留部署結果，--no-cache 不用 build cache
```

`scripts/e2e/mcp.py` 也可以直接拿來手動呼叫工具，例如 `python3 -I scripts/e2e/mcp.py get_status '{"project": "guestbook"}'`。

### 接到 Claude Code

```bash
claude mcp add berth -- <berth 目錄>/bin/berth-mcp   # 用打包版的話，換成解開的位置
```

### 接到 Claude Desktop

在 `~/Library/Application Support/Claude/claude_desktop_config.json` 加入（路徑換成你的實際路徑）：

```json
{
  "mcpServers": {
    "berth": {
      "command": "<berth 目錄>/bin/berth-mcp"
    }
  }
}
```

## CLI 與 herdr 桌面版

`bin/berth` 是給人（和其他 app）用的小指令，只做 agent 以外也需要的事：

```bash
bin/berth status [--project P] [--json]       # 按專案列出部署的服務，標出程式碼是否比部署的版本新
bin/berth redeploy [--detach] [--json] P S    # 重新部署；--detach 在背景跑，進度寫在 ~/.berth/P/S.redeploy.json
bin/berth token set|account|check|delete      # Cloudflare API token（見「公開到網路」）
bin/berth update [--check]                    # 換成 GitHub 上的最新版
```

`integrations/herdr-app/berth/` 是 herdr 桌面版的 mod：按專案分組、顯示「source changed / up to date」、一鍵重新部署。
啟停、log、shell 交給既有的 Docker mod，這裡不重複做。安裝：

```bash
ln -s <berth 目錄>/integrations/herdr-app/berth ~/.config/herdr-app/mods/berth
herdr-app check ~/.config/herdr-app/mods/berth
# 在 ~/.config/herdr-app/keys.json 的 global 加上 "cmd-shift-b": "mod.open:berth"
```

mod 預設用 `~/andrewyang/berth/bin/berth`，路徑不同的話改 `main.js` 開頭的 `BERTH`。

## 公開到網路（Cloudflare）

`expose_service` 把本機的服務公開成 `https://<host>`，預設要登入（Cloudflare Access）才看得到：

```
使用者 → Cloudflare Access（登入）→ Tunnel「berth」→ berth-cloudflared → berth-traefik → 服務
```

- 所有服務共用一個 tunnel 和一個 `berth-cloudflared` container（在 `berth-edge` 網路，和 proxy 相通）
- 請求帶著公開的 Host 進到 proxy，proxy 用 `~/.berth/public.json` 產生的路由轉給服務，不經過本機那條加 `[berth]` 標題的路由
- `access`：現有的 reusable policy 名稱、`access_emails`（berth 幫這個服務建 policy，取消公開時一起刪），或 `public`（不登入）
- `set_access_env: true` 會在服務上設 `CF_ACCESS_TEAM_DOMAIN`、`CF_ACCESS_AUD`，給自己會驗證 Access JWT 的 app 用；取消公開時拿掉
- 前端的 `build_env` 有用到其他服務的本機網址（例如 `VITE_API_URL=http://api.guestbook.localhost`）時，那些服務預設掛在前端網址底下：`https://<前端 host>/_berth/<服務名稱>`。proxy 會先去掉這段前綴再轉給後端，所以後端收到的路徑跟原本一樣。前端和 API 是同一個網址、同一個 Access 登入，不會有 CORS 問題，專案也不用改。前提是前端用 `build_env` 的值當開頭、再接上路徑來組網址；如果用 `new URL('/x', base)` 這種寫法，或後端會重新導向到寫死的絕對路徑，就改用 `backend_hosts` 讓後端各自有自己的網址（這時後端若也要登入，瀏覽器跨網址呼叫不會帶 Access cookie，通常要設 `backend_access: public`，靠 API 自己的驗證）
- 電腦關機，網址就連不到；免費憑證只涵蓋一層子網域，所以 host 要像 `myapp.example.com`，不能是 `a.b.example.com`

### API token

到 Cloudflare 後台 → My Profile → API Tokens 建一個 token，權限：

| 範圍 | 權限 |
|---|---|
| Account | Cloudflare Tunnel：Edit |
| Account | Access: Apps and Policies：Edit |
| Account | Access: Organizations, Identity Providers, and Groups：Read（`set_access_env` 和 `berth token check` 用） |
| Zone（只選要用的網域） | DNS：Edit、Zone：Read |

```bash
bin/berth token set      # 存進系統的安全儲存：macOS Keychain、Windows 認證管理員、Linux Secret Service
bin/berth token account  # token 看得到多個帳號時，列出來；再用 berth token account <id> 選一個
bin/berth token check    # 檢查讀得到哪些東西
```

環境變數 `CLOUDFLARE_API_TOKEN` 會蓋過存起來的 token（測試、或沒有安全儲存的環境例如 WSL）。選好的帳號記在 `~/.berth/public.json`；環境變數 `CLOUDFLARE_ACCOUNT_ID` 會蓋過它。

## 試跑範例

`examples/guestbook` 是刻意不附 Dockerfile 的三服務專案（Vite 前端、Express API、Postgres）。接好 MCP 後，對 agent 說：

> 把 <berth 目錄>/examples/guestbook 部署到本機，專案名稱 guestbook

預期 agent 會：分析 → 建 postgres → build 並啟動 api（帶 `DATABASE_URL`）→ 以 api 的網址當 `VITE_API_URL` build 前端 → 啟動 web → 給你 `http://web.guestbook.localhost`。

## 環境變數

| 變數 | 預設 | 說明 |
|---|---|---|
| `BERTH_HTTP_PORT` | `80` | 本機反向代理的 port |
| `BERTH_DOMAIN` | `localhost` | 網址後綴 |
| `BERTH_STATE_DIR` | `~/.berth` | 存 Dockerfile 與 CLI 重新部署進度的位置 |
| `BERTH_ZBPACK_JSON` | `berth-mcp` 旁邊，再找 PATH | helper 路徑 |
| `BERTH_DOCKER` | 自動尋找 | docker CLI 路徑 |
| `BERTH_TUNNEL_NAME` | `berth` | 共用的 Cloudflare Tunnel 名稱 |
| `CLOUDFLARE_API_TOKEN` | 系統安全儲存 | 蓋過 `berth token set` 存的 token |
| `CLOUDFLARE_ACCOUNT_ID` | token 唯一看得到的帳號 | 指定 Cloudflare 帳號 |

## 目前的限制（v0.1）

- 只部署到本機 Docker；遠端機器之後用 `docker context` 或 SSH 擴充
- 前端 build 時變數會寫進 image 的 ENV，不要放密鑰
- 專案自己的 build 步驟（例如先產生要 COPY 的檔案）berth 不會代跑，重新部署前要自己先跑
- 「程式碼是否有變更」看的是整個 build 目錄，沒被 COPY 進 image 的檔案（例如文件）改了也會算有變更
- 還沒接 zbplan（AI 修 Dockerfile）；目前由呼叫 MCP 的 agent 自己讀 log、改 Dockerfile 後重試
