# Guestbook（部署測試用範例）

三個服務，刻意**不附 Dockerfile**，用來測試 deployer 能不能自己判斷、build、串起來：

| 服務 | 技術 | 需要的環境變數 |
|---|---|---|
| `api/` | Node + Express | `DATABASE_URL`（必要）、`PORT`、`CORS_ORIGIN` |
| `web/` | Vite + React（靜態網站） | `VITE_API_URL`（**build 時**就要給） |
| 資料庫 | Postgres | — |

故意保留的「坑」，用來驗證 agent 的流程：

- `web` 的 API 網址在 build 時就被寫死，所以要先決定 api 的網址，web 才能 build。
- `api` 啟動時會等資料庫，並自己建立資料表。
