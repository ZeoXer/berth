# deployer

讓 AI agent 透過 MCP 把一個專案（前端、後端、資料庫）部署成本機 Docker 上的 container。
build 的判斷沿用 Zeabur 開源的 [zbpack](https://github.com/zeabur/zbpack)（MPL-2.0），以函式庫方式引用、未修改其原始碼。

## 架構

```
AI（Claude Code / Claude Desktop）
  │ MCP（stdio）
  ▼
bin/deployer-mcp ── docker CLI ──► 本機 Docker（OrbStack）
  │                                  ├─ deployer-<project>  專案私有網路
  └─ bin/zbpack-json（zbpack）        ├─ <project>--<service> 服務 container
                                     ├─ deployer-traefik    反向代理（127.0.0.1:80）
                                     └─ volume              資料庫資料
```

- 服務網址：`http://<service>.<project>.localhost`
- 同專案的服務用服務名稱互連，例如 `postgres://...@postgres:5432/...`
- 狀態全部記在 Docker 上（環境變數在 container 設定裡，其餘在 label、volume 上），沒有另外的狀態檔
- 每次 build 用的 Dockerfile 存在 `~/.deployer/<project>/<service>.Dockerfile`

## MCP 工具

| 工具 | 作用 |
|---|---|
| `analyze_project` | 找出服務、判斷前後端、需要的資料庫、讀了哪些環境變數（標出 build 時變數） |
| `create_database` | 起 postgres / mysql / redis / mongodb，產生密碼、等到可連線，回傳 `DATABASE_URL` 等 |
| `build_service` | 依序使用：傳入的 Dockerfile → 專案自己的 Dockerfile → zbpack 產生的。失敗時回傳 log 讓 agent 修 |
| `run_service` | 起 container、接上 Traefik、做 HTTP health check，回傳網址與 log。重新部署時，沒傳的設定（環境變數、port、health 路徑、volume）沿用上一個 container；可用 `env_file` 從檔案讀值、`unset_env` 刪變數、`volumes` 掛持久目錄 |
| `stop_service` / `start_service` | 暫停 / 恢復服務或整個專案，container 和設定都保留 |
| `get_logs` / `get_status` | 查 log、查狀態 |
| `destroy` | 移除服務或整個專案的 container、image、網路，並清掉沒在用的 build cache（BuildKit 無法區分是哪個專案的 cache，所以會清掉所有專案沒在用的 cache，其他專案下次 build 會慢一點）；資料庫資料和存下來的 Dockerfile 預設保留（`remove_data=true` 才刪）。只剩殘留物（例如只剩 volume）的專案也清得掉 |

## 安裝

需要 Go 1.25 以上、Docker（OrbStack 或 Docker Desktop）。

```bash
cd ~/andrewyang/deployer

# 1. MCP server
go mod tidy && go build -o bin/deployer-mcp ./cmd/deployer-mcp

# 2. zbpack helper（獨立 module，第一次會下載 zbpack、BuildKit 等依賴，需要幾分鐘）
(cd tools/zbpack-json && go get github.com/zeabur/zbpack@latest && go mod tidy && go build -o ../../bin/zbpack-json .)

# 3. 檢查與測試
bin/deployer-mcp -check
go test ./...

# 4. 端對端測試（需要 Docker；實際部署 examples/guestbook 成專案 e2e-guestbook，
#    驗證重新部署沿用設定、stop/start、destroy，跑完自動清掉，約 2～3 分鐘）
python3 -I scripts/e2e/e2e.py            # --keep 保留部署結果，--no-cache 不用 build cache
```

`scripts/e2e/mcp.py` 也可以直接拿來手動呼叫工具，例如 `python3 -I scripts/e2e/mcp.py get_status '{"project": "guestbook"}'`。

### 接到 Claude Code

```bash
claude mcp add deployer -- ~/andrewyang/deployer/bin/deployer-mcp
```

### 接到 Claude Desktop

在 `~/Library/Application Support/Claude/claude_desktop_config.json` 加入（路徑換成你的實際路徑）：

```json
{
  "mcpServers": {
    "deployer": {
      "command": "/Users/<你>/andrewyang/deployer/bin/deployer-mcp"
    }
  }
}
```

## 試跑範例

`examples/guestbook` 是刻意不附 Dockerfile 的三服務專案（Vite 前端、Express API、Postgres）。接好 MCP 後，對 agent 說：

> 把 ~/andrewyang/deployer/examples/guestbook 部署到本機，專案名稱 guestbook

預期 agent 會：分析 → 建 postgres → build 並啟動 api（帶 `DATABASE_URL`）→ 以 api 的網址當 `VITE_API_URL` build 前端 → 啟動 web → 給你 `http://web.guestbook.localhost`。

## 環境變數

| 變數 | 預設 | 說明 |
|---|---|---|
| `DEPLOYER_HTTP_PORT` | `80` | 本機反向代理的 port |
| `DEPLOYER_DOMAIN` | `localhost` | 網址後綴 |
| `DEPLOYER_STATE_DIR` | `~/.deployer` | 存 Dockerfile 的位置 |
| `DEPLOYER_ZBPACK_JSON` | `bin/zbpack-json` | helper 路徑 |
| `DEPLOYER_DOCKER` | 自動尋找 | docker CLI 路徑 |

## 目前的限制（v0.1）

- 只部署到本機 Docker；遠端機器之後用 `docker context` 或 SSH 擴充
- 前端 build 時變數會寫進 image 的 ENV，不要放密鑰
- 還沒接 zbplan（AI 修 Dockerfile）；目前由呼叫 MCP 的 agent 自己讀 log、改 Dockerfile 後重試
