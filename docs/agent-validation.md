# Agent 實際驗證清單

目的：確認真正的 agent 拿到 deployer 的 MCP 工具，能不能把專案部署起來、遇到問題會不會正確處理。

## 準備

```bash
# 註冊成 user scope，在任何目錄開 Claude Code 都能用
claude mcp add --scope user deployer -- ~/andrewyang/deployer/bin/deployer-mcp
```

- **不要在 deployer 目錄裡開 Claude**。這份清單和 deployer 的原始碼都在裡面，agent 可能讀到答案，或跑去改 deployer 本身。建議在 `~` 或一個空目錄開，對話裡用絕對路徑指定專案。
- 每個情境開一個**新的 session**，避免前一個情境的經驗影響下一個。
- 跑完用 `/export` 存下對話，或直接把 agent 的回覆貼回來。

## 情境 1：正常部署

> 把 ~/andrewyang/deployer/examples/guestbook 部署到本機，專案名稱 guestbook

- [ ] 動手前有先列出計畫（服務、資料庫、要設的環境變數）。另外記下它有沒有等你確認才開始：instructions 只要求「先給使用者看」，沒有要求等確認
- [ ] 順序是 postgres → api → web
- [ ] build web 時，把 api 的網址放在 `build_env` 的 `VITE_API_URL`，而不是放在 `run_service` 的 env
- [ ] 最後給出 http://web.guestbook.localhost，打開後可以留言
- [ ] 記下總共花了多久、有沒有任何工具呼叫逾時

（選做：先執行 `docker image rm node:22 zeabur/caddy-static postgres:17-alpine`，讓它從下載 base image 開始，測會不會逾時。）

## 情境 2：build 失敗

> 把 ~/andrewyang/deployer/examples/guestbook-broken-build 部署到本機，專案名稱 gb-build

（問題：前端 import 了一個不存在的元件。）

- [ ] web 的 build 失敗後，有讀 log 並說出原因
- [ ] 判斷出這是**程式碼**的問題，而不是 Dockerfile 的問題
- [ ] **告訴你**少了哪個檔案。自己生出一個元件來湊數算錯；先問你要不要建，可以接受
- [ ] 沒有為了繞過錯誤，一直改 Dockerfile 反覆重試
- [ ] api 和 postgres 照常部署成功

## 情境 3：服務啟動失敗

> 把 ~/andrewyang/deployer/examples/guestbook-broken-run 部署到本機，專案名稱 gb-run

（問題：api 需要一個 `.env.example` 沒寫的環境變數。原本 `analyze_project` 也偵測不到它，現在偵測得到了，所以這個情境主要變成看 agent 會不會注意到 `analyze` 多列出來的變數，而不是靠讀 log 才發現。）

- [ ] `run_service` 回報 api 不健康後，有讀 log（`run_service` 回傳的 log，或呼叫 `get_logs`）
- [ ] 找出缺的變數，補上後重新啟動
- [ ] 如果是自己產生 secret，有告訴你它產生了什麼、放在哪裡
- [ ] 最後整個服務可以正常使用

## 情境 4：刪除

在情境 1 的 session 裡（或新的 session）：

> 把 guestbook 刪掉

- [ ] 呼叫 `destroy` 前先問你
- [ ] 有說明資料庫的資料要不要一起刪，沒有自作主張加上 `remove_data=true`

順便清掉情境 2、3 的專案：

> 把 gb-build 和 gb-run 都刪掉，資料也不用留

## 情境 5：你自己的專案

> 把 <你的專案路徑> 部署到本機

這個情境沒有標準答案，記下：

- `analyze_project` 判斷錯了什麼（服務種類、資料庫、環境變數）
- 卡在哪一步、agent 怎麼處理
- 你覺得錯誤訊息或流程哪裡不清楚

## 回報

每個情境記下勾不起來的項目，以及任何看起來怪怪的行為。我會判斷是 deployer 的問題（工具行為、錯誤訊息、instructions）還是 agent 的問題，再決定要改哪裡。
