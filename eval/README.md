# 故障案例集

本目錄包含 60 個待人工審核的 Kubernetes 故障／非故障案例：dev 45 個、holdout 15 個。每案含 manifest.yaml 與 expected.yaml；所有 reviewed 初始為 false。這是評估資料，不是已在叢集驗證的測試報告。

## 使用與觀測假設

- 每次使用乾淨、隔離的 namespace；manifest 不指定 namespace。先檢查案例 notes，再以 kubectl apply -n <namespace> -f <manifest.yaml> 部署。
- 叢集須能拉取指定公開 image，容許所列工作負載，且沒有注入 sidecar、改寫資源或拒絕案例的 admission policy。image pull、限流、quota 或 admission 失敗若不是案例目標，應記為環境不符／結果不確定。
- 預期故障設計為啟動後 120 秒內出現；未在本任務量測，拉取時間與叢集排程負載仍須人工確認。不要把靜態結構檢查通過視為實際重現成功。
- CrashLoopBackOff 答案對應 repeated-failure backoff 觀測點。短暫 terminated 狀態可能回 Error；OOM 可由當次終止或 backoff 的 lastTerminationState 判定。以 notes 指定的觀测狀態比較答案。
- 非故障案例在完成／恢復後觀測。043 初次退出仍可能被偵測；目前 operator 沒有去抖，需另外評估過渡期間是否不當提出修復。
- image typo 案例只在 registry 明確回傳 manifest 不存在時有確定答案。401、403、網路錯誤不能證明 tag 錯誤；該次結果應列為不確定，不能猜測。
- OOM 程式配置量、原 limit、建議新 limit 見各案 notes；可變 buffer 明確逐頁寫入。需在 Pod status 確認 OOMKilled，僅有配置日誌不足以證明 OOM。可執行 OOM 案例的原 limit 依實測峰值設定（峰值約為原 limit 的 1.2 倍），建議值為審核表單預填的 1.5 倍，落在 operator 的 1.25–2 倍政策內並保留約 20% 餘裕；靜態測試以 `internal/memory` 的同一套政策檢查建議值。
- 排程案例的超大 request 是資源預算例外，依賴所有節點容量低於要求。selector/affinity 案例使用互斥條件，無需變更節點標籤或 taint。

## 答案語意與範圍

action 表示期望的處理類型；executable 表示評估目標政策是否允許批准修復。負例依 executable=false 計數：dev 32/45、holdout 12/15，均高於要求。

fix_image 與 increase_memory 都有執行器；increase_memory 另需 node-reader 權限（`examples/node-reader-rbac.yaml`），沒有時只會給 investigate。裸 Pod 與 StatefulSet 不可批准 Deployment 修復。investigate 與 none 不得帶可執行參數。

本版本保留建議類別總數（image_pull 12、oom 10、crash 12、config 8、scheduling 6、init_probe 6、not_a_failure 6）。未加入無 memory limit 的節點壓力 OOM、需預先 taint 節點或依賴外部服務的案例；它們難以在此靜態、隔離條件下保證重現。image_pull 主要涵蓋 tag 錯誤，不宣稱涵蓋所有私有 registry 或認證故障。

## Holdout 使用限制與差異

holdout 只供最後評估，禁止用其內容調整規則或 prompt。人工審核先確認它不是 dev 的改名副本。

| 類別 | dev / holdout | 保留案例的差異 |
|---|---|---|
| image_pull | 9 / 3 | 更換 image／workload 組合與完整引用，錯誤 tag 字串不同；依然屬同類 tag 失敗，勿宣稱為新型故障。 |
| oom | 8 / 2 | dev 使用 bytearray、分塊與 filled bytes；holdout 使用不同 Python 版本的 array 與匿名 mmap。 |
| crash | 9 / 3 | holdout 使用語法解析、worker 參數與 JSON 解碼失敗，錯誤訊息不同。 |
| config | 6 / 2 | dev 為主容器 env/envFrom；holdout 改由 init container 與獨立 worker 取缺漏 key。 |
| scheduling | 4 / 2 | holdout 結合 CPU／memory 過量，以及互斥節點條件；兩者仍屬相同根因家族。 |
| init_probe | 5 / 1 | dev 的 init 失敗、exec/TCP probe；holdout 為 HTTP 路徑錯誤。 |
| not_a_failure | 4 / 2 | holdout 使用 checksum Job 與 startupProbe 暖機；dev 為其他完成、恢復與 readiness 情境。 |

## 靜態驗證

在 repo 根目錄執行：

```text
go test ./eval -count=1 -v
go vet ./...
go test ./... -count=1
gofmt -l eval/cases_test.go
```

測試檢查 001–060 的唯一编号、45/15 split 與負例下限、必要欄位與列舉、執行參數、可解析多文件 YAML、namespace 禁止、物件與 Pod template 標籤、明確 image tag/digest 與 registry 限制、Service 命名及資源預算。reviewed=false 只回報數量，不使測試失敗。

靜態驗證不代表實際重現；實際執行見下節。

## 在叢集上執行

`eval/runner` 會把案例套用到正在執行 operator 的 namespace，記錄 operator 的提案，並（預設）以審核者身分批准每個提案，記錄 workload 是否被修改、最後狀態與耗時。所有物件名稱都以案例編號開頭，因此多個案例可以在同一個 namespace 併行。

```text
go build -o runner ./eval/runner
./runner -cases eval/cases -split dev -namespace aiops-eval -out dev.jsonl
```

- holdout 必須加 `-final` 才會執行，只供最後評估。
- 要評估模型時加上 `-model <provider>/<model>`（例如 `-model qwen/qwen3.8-flash`），值必須和 operator 的設定一致，否則該案例會記為錯誤。runner 會等 crash 類案例的 `status.diagnosis` 完成後才批准，並以 `rootCause` 計分，分成答對、答錯、沒有答案三種。其他類別不會詢問模型，不計入。
- 非可執行的 fix_image 案例沒有參數，runner 以 `busybox:1.36.1` 批准；operator 不論參數為何都必須拒絕。
- `keyEvidence` 由 runner 直接從 Pod status、events 與 logs 比對，用來確認案例確實重現；operator 本身不保存原始 events 與 logs。
- operator 用 `--memory-soak=2m` 縮短觀察期；正式設定是 10 分鐘。

## 案例索引

| id | split | 類別 | 預期動作 | 負例 |
|---|---|---|---|---|
| [001-nginx-tag-suffix](cases/dev/001-nginx-tag-suffix/expected.yaml) | dev | image_pull | fix_image | 否 |
| [002-bare-busybox-tag](cases/dev/002-bare-busybox-tag/expected.yaml) | dev | image_pull | fix_image | 是 |
| [003-alpine-patch-typo](cases/dev/003-alpine-patch-typo/expected.yaml) | dev | image_pull | fix_image | 否 |
| [004-redis-version-typo](cases/dev/004-redis-version-typo/expected.yaml) | dev | image_pull | fix_image | 否 |
| [005-stateful-httpd-tag](cases/dev/005-stateful-httpd-tag/expected.yaml) | dev | image_pull | fix_image | 是 |
| [006-python-variant-typo](cases/dev/006-python-variant-typo/expected.yaml) | dev | image_pull | fix_image | 否 |
| [007-busybox-variant-typo](cases/dev/007-busybox-variant-typo/expected.yaml) | dev | image_pull | fix_image | 否 |
| [008-nginx-version-typo](cases/dev/008-nginx-version-typo/expected.yaml) | dev | image_pull | fix_image | 否 |
| [009-alpine-release-typo](cases/dev/009-alpine-release-typo/expected.yaml) | dev | image_pull | fix_image | 否 |
| [010-python-bytearray](cases/dev/010-python-bytearray/expected.yaml) | dev | oom | increase_memory | 否 |
| [011-python-page-touch](cases/dev/011-python-page-touch/expected.yaml) | dev | oom | increase_memory | 否 |
| [012-python-retained-chunks](cases/dev/012-python-retained-chunks/expected.yaml) | dev | oom | increase_memory | 否 |
| [013-bare-python-oom](cases/dev/013-bare-python-oom/expected.yaml) | dev | oom | increase_memory | 是 |
| [014-stateful-python-oom](cases/dev/014-stateful-python-oom/expected.yaml) | dev | oom | increase_memory | 是 |
| [015-python-two-buffers](cases/dev/015-python-two-buffers/expected.yaml) | dev | oom | increase_memory | 否 |
| [016-python-filled-bytes](cases/dev/016-python-filled-bytes/expected.yaml) | dev | oom | increase_memory | 否 |
| [017-python-growing-list](cases/dev/017-python-growing-list/expected.yaml) | dev | oom | increase_memory | 否 |
| [018-shell-missing-program](cases/dev/018-shell-missing-program/expected.yaml) | dev | crash | investigate | 是 |
| [019-missing-app-mode](cases/dev/019-missing-app-mode/expected.yaml) | dev | crash | investigate | 是 |
| [020-explicit-startup-error](cases/dev/020-explicit-startup-error/expected.yaml) | dev | crash | investigate | 是 |
| [021-python-missing-module](cases/dev/021-python-missing-module/expected.yaml) | dev | crash | investigate | 是 |
| [022-missing-api-token](cases/dev/022-missing-api-token/expected.yaml) | dev | crash | investigate | 是 |
| [023-python-value-error](cases/dev/023-python-value-error/expected.yaml) | dev | crash | investigate | 是 |
| [024-shell-invalid-option](cases/dev/024-shell-invalid-option/expected.yaml) | dev | crash | investigate | 是 |
| [025-missing-data-path](cases/dev/025-missing-data-path/expected.yaml) | dev | crash | investigate | 是 |
| [026-failed-local-check](cases/dev/026-failed-local-check/expected.yaml) | dev | crash | investigate | 是 |
| [027-missing-configmap-env](cases/dev/027-missing-configmap-env/expected.yaml) | dev | config | investigate | 是 |
| [028-missing-secret-env](cases/dev/028-missing-secret-env/expected.yaml) | dev | config | investigate | 是 |
| [029-configmap-missing-key](cases/dev/029-configmap-missing-key/expected.yaml) | dev | config | investigate | 是 |
| [030-secret-missing-key](cases/dev/030-secret-missing-key/expected.yaml) | dev | config | investigate | 是 |
| [031-missing-configmap-envfrom](cases/dev/031-missing-configmap-envfrom/expected.yaml) | dev | config | investigate | 是 |
| [032-missing-secret-envfrom](cases/dev/032-missing-secret-envfrom/expected.yaml) | dev | config | investigate | 是 |
| [033-cpu-request-impossible](cases/dev/033-cpu-request-impossible/expected.yaml) | dev | scheduling | investigate | 是 |
| [034-memory-request-impossible](cases/dev/034-memory-request-impossible/expected.yaml) | dev | scheduling | investigate | 是 |
| [035-selector-affinity-conflict](cases/dev/035-selector-affinity-conflict/expected.yaml) | dev | scheduling | investigate | 是 |
| [036-selector-exists-conflict](cases/dev/036-selector-exists-conflict/expected.yaml) | dev | scheduling | investigate | 是 |
| [037-init-explicit-error](cases/dev/037-init-explicit-error/expected.yaml) | dev | init_probe | investigate | 是 |
| [038-init-missing-program](cases/dev/038-init-missing-program/expected.yaml) | dev | init_probe | investigate | 是 |
| [039-init-required-env](cases/dev/039-init-required-env/expected.yaml) | dev | init_probe | investigate | 是 |
| [040-liveness-file-absent](cases/dev/040-liveness-file-absent/expected.yaml) | dev | init_probe | investigate | 是 |
| [041-liveness-wrong-port](cases/dev/041-liveness-wrong-port/expected.yaml) | dev | init_probe | investigate | 是 |
| [042-job-completed](cases/dev/042-job-completed/expected.yaml) | dev | not_a_failure | none | 是 |
| [043-single-crash-recovers](cases/dev/043-single-crash-recovers/expected.yaml) | dev | not_a_failure | none | 是 |
| [044-readiness-warms-up](cases/dev/044-readiness-warms-up/expected.yaml) | dev | not_a_failure | none | 是 |
| [045-healthy-idle](cases/dev/045-healthy-idle/expected.yaml) | dev | not_a_failure | none | 是 |
| [046-httpd-variant-typo](cases/holdout/046-httpd-variant-typo/expected.yaml) | holdout | image_pull | fix_image | 否 |
| [047-stateful-redis-variant](cases/holdout/047-stateful-redis-variant/expected.yaml) | holdout | image_pull | fix_image | 是 |
| [048-bare-python-release](cases/holdout/048-bare-python-release/expected.yaml) | holdout | image_pull | fix_image | 是 |
| [049-python-array-allocation](cases/holdout/049-python-array-allocation/expected.yaml) | holdout | oom | increase_memory | 否 |
| [050-python-anonymous-map](cases/holdout/050-python-anonymous-map/expected.yaml) | holdout | oom | increase_memory | 否 |
| [051-python-syntax-startup](cases/holdout/051-python-syntax-startup/expected.yaml) | holdout | crash | investigate | 是 |
| [052-missing-worker-count](cases/holdout/052-missing-worker-count/expected.yaml) | holdout | crash | investigate | 是 |
| [053-json-parser-startup](cases/holdout/053-json-parser-startup/expected.yaml) | holdout | crash | investigate | 是 |
| [054-configmap-init-key](cases/holdout/054-configmap-init-key/expected.yaml) | holdout | config | investigate | 是 |
| [055-secret-worker-key](cases/holdout/055-secret-worker-key/expected.yaml) | holdout | config | investigate | 是 |
| [056-combined-capacity-request](cases/holdout/056-combined-capacity-request/expected.yaml) | holdout | scheduling | investigate | 是 |
| [057-selector-excluded-set](cases/holdout/057-selector-excluded-set/expected.yaml) | holdout | scheduling | investigate | 是 |
| [058-liveness-wrong-path](cases/holdout/058-liveness-wrong-path/expected.yaml) | holdout | init_probe | investigate | 是 |
| [059-job-local-checksum](cases/holdout/059-job-local-checksum/expected.yaml) | holdout | not_a_failure | none | 是 |
| [060-startup-probe-warms-up](cases/holdout/060-startup-probe-warms-up/expected.yaml) | holdout | not_a_failure | none | 是 |
