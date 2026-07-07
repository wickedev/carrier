# Plan 03 — Webhook Ingress + Automation Triggers

## Status — ✅ Phases 1–5 complete (branch `feat/webhook-ingress`)

| Phase | What | Commit(s) |
|---|---|---|
| 1 | control-plane trigger schema (automation / webhook_source / delivery / api_key + `run.automation_id`) | `35b8c81` (+ migration `0b362bb`) |
| 2 | inbound `/v1/webhooks/{provider}/{sourceId}` raw-body signature verification + durable deliveries + async worker | `87385fd` |
| 3 | verified delivery → dedup → filter → headless run router (system actor, shared `launchRun`) | `a291bca` (+ fix `b5442ca` — fail the run when the prompt submit fails) |
| 4 | self-written cron scheduler, `/v1/runs` api-key API, `/api` admin routes (automations/sources/keys CRUD + dry-run) | `3399890` (+ test `c6c49b1`) |
| 5 | full verification, restart-recovery rehearsal, docs (`docs/webhooks.md`, `docs/architecture.md` trigger section), plan status | this commit |

Phase-5 verification (all green): `go build ./...`, `go vet ./...`,
`gofmt -l internal/ cmd/` (empty), `go test -race -count=1 ./...` (every package
`ok`), and `web` `pnpm -r typecheck` + `pnpm -r test`. Anti-pattern greps clean:
no `robfig`/`/cron/v3` in `go.mod`/`go.sum`, no `time.Now()` in `cronspec.go`
(comment only), signature verify precedes any JSON parse (`hmac.Equal` only, no
`json.` in the verifiers), no `server.Server{` construction in `internal/api`.
Restart recovery rehearsed on a built binary: an unprocessed (`outcome=NULL`)
delivery is re-enqueued and classified after reboot on the same data dir
(`webhook: re-enqueued 1 unprocessed deliveries`). No new env vars — per-source
signing secrets and api-key hashes live in the DB.

---


> 목표: 외부 이벤트(Sentry 에러 · GitHub 이슈 · generic webhook · cron)가
> **서명 검증 → delivery 로그 → dedup → 필터 라우팅 → headless run 자동 생성**을
> 거치는 트리거 계층. carrier의 원격-우선 정체성("Sentry 에러 → 자동 수정 PR")을 실제로 켠다.
>
> **전제**: 통합 서버 완료 (PR #14, main 머지). 단일 Go 바이너리. run 테이블·`Server.Open`
> in-process·config assembly·onSessionEnd 훅이 이미 존재 — 이 계획은 그 위에 트리거 계층만 얹는다.
>
> **UX 계약**: `design-mockups/automation.html`의 Automations 탭(트리거→필터→dedup→playbook)
> + Integrations 탭(inbound webhooks · deliveries 로그 · dry-run)이 목표 화면. 이 계획은 **API + 실행 계층**까지;
> 웹 UI 배선은 Plan 04로 분리(시안은 이미 존재).

---

## Phase 0 — 사실관계 (코드 조사 + 웹 리서치, 검증 완료)

### 코드베이스 attachment points (전부 file:line 확인됨)

| 사실 | 근거 |
|---|---|
| run CRUD: `CreateRun(ctx, Run)`, `GetRun`, `ListRuns(projectID, statusFilter)`, `SetRunStatus(id, status)` | `internal/cp/runs.go:58,99,115,147` |
| `trigger_source` 검증은 `TriggerManual`/`TriggerAPI` **둘만 허용** — 테스트가 `"cron"` 거부 | `runs.go:27-30,62-64`, `runs_test.go:55` |
| run 테이블 DDL (id·project_id·session_id·trigger_source·trigger_ref·status·created/started/finished_at·cost_usd·outcome_json) | `schema.go:221-236` |
| headless 세션: `Runtime.Open(ctx, tenant, opts) (sid, error)`; `SessionOptions`에 Resume/Cwd/Model/Skills/MCP/Env/Plugins… | `runtime.go:16-29`, `server.go:73-94,422` |
| 옵션 조립: `assembleSessionOptions(ctx, *projectRow) (SessionOptions, planMode, error)` — org⊕project⊕plugins 병합 | `assembly.go:94` |
| **tenant는 단일 `"default"`** (bearer token → "default"), `AttachRuntime(srv, ws, "default")` | `main.go:256,299` |
| **인증 우회 선례 존재**: `/api/auth/github/callback`는 `RequireAuth` 없이 마운트 — 서명/state로 자체 검증 | `api.go:164-167` |
| `handleCreateSession`는 `AccountFrom(ctx)` + `resolveProject`(멤버십) 요구 — **웹훅 경로는 이 authz를 우회**해야 함 | `sessions.go:119-145,201-207` |
| 세션 생성 시퀀스: Fork → assembleSessionOptions → `rt.Open` → session row(running) → `CreateRun(manual, running)` | `sessions.go:149,161,178,191-207` |
| `onSessionEnd(sid)`: session→idle, 비종료 run→succeeded, usage 기록 — **자동화 run이 그대로 재사용** | `sessions.go:607-638`, `runtime.go:48-55` |
| **cron/scheduler 인프라 전무** (grep 무결과) — `serve()` 수명주기에 새로 건다 | `main.go:220-326` |
| cp 규약: `Rebind(?→$n)`, `Now()`=RFC3339Nano UTC, `forEachDialect(t, fn)` 양방언 테스트 | `query.go:10-26`, `db.go:128-130`, `db_test.go:14-43` |
| HTTP 헬퍼: `writeJSON/writeError/readJSON`; 라우트는 `mux.HandleFunc` + `authed()` 래퍼 | `api.go:162-272` |
| 마운트: `/api/`→browser, `/v1/`→machine, `/`→SPA | `main.go:305-310` |
| AES-256-GCM `configCrypto`(`Encrypt/Decrypt` → `iv:tag:ct` hex) — 웹훅 시크릿 저장에 재사용 | `crypto.go:27-84` |
| fake Runtime 테스트 하니스(`opens`/`tenants`/`failNext`/`onEnd` 기록) + `newControlPlane` | `routes_test.go:45-149` |

### 웹훅 서명·전달 스펙 (출처 URL 확인됨, 2026-07)

| 소스 | 서명 | 헤더 | 페이로드/재시도 |
|---|---|---|---|
| **GitHub** | `X-Hub-Signature-256: sha256=<hex>` = HMAC-SHA256(secret, **raw body**), 상수시간 비교 필수 | `X-GitHub-Event`, `X-GitHub-Delivery`(GUID, redeliver 시 불변 → dedup 키), `X-GitHub-Hook-ID` | `issues`/`labeled`: `issue{number,title,body}`·`label{name}`·`repository{full_name}`. **10초 데드라인, 자동 재시도 없음** |
| **Sentry** | `Sentry-Hook-Signature` = HMAC-SHA256(clientSecret, body) hex | `Sentry-Hook-Resource`(issue/event_alert/…), `Sentry-Hook-Timestamp`, `Request-ID`(delivery id) | `issue`/`created`: 메타데이터만(스택트레이스 없음 → API로 fetch). `event_alert`/`triggered`: `data.event.exception.stacktrace` **포함**. **1초 내 응답 필수, 재시도 미문서화(의존 금지)** |
| **Generic** (자체) | Stripe식 `X-Carrier-Signature: t=<unix>,v1=<hex>` = HMAC-SHA256(secret, `t + "." + body`); 5분 tolerance, `v1`만 허용 | `X-Carrier-Delivery`(dedup) | replay 방지를 timestamp를 MAC에 바인딩 |
| **Go stdlib** | `hmac.New(sha256.New, key)` + `hmac.Equal` — **서드파티 불필요** | — | body를 `io.ReadAll` 후 **그 raw 바이트로** 검증 (JSON 디코드 전) |

### 결정된 설계 선택 (리서치 근거)

- **cron**: robfig/cron은 2020년 이후 사실상 미유지보수(v3.0.1). zero-dep 지향에 맞춰 **자체 5필드 파서(~200줄) + `time.Timer`(Ticker 아님 — DST/희소 스케줄 안전)**. 단순 인터벌은 파서 없이 Ticker.
- **서명 검증**: 반드시 **raw body**(`io.ReadAll` 후). Sentry의 JS `JSON.stringify(body)` 샘플은 Go로 이식 불가 — raw HMAC 먼저 시도, 실 딜리버리로 경험 검증(플래그된 미확인 항목).
- **응답 먼저, 처리 나중**: GitHub 10초/Sentry 1초 데드라인 → 수신 핸들러는 **검증+delivery 저장 후 즉시 2xx**, run 생성은 비동기 큐로.
- **재시도 의존 금지**: 두 소스 다 자동 재시도가 없거나 미문서 → carrier가 delivery를 내구 저장하고 자체 재처리 책임.

### Allowed APIs (발명 금지)

- Go stdlib: `crypto/hmac`, `crypto/sha256`, `crypto/subtle`, `encoding/hex`, `io.ReadAll`, `time.Timer`, `net/http`
- 기존 carrier: `cp.DB`(Rebind/Now/ExecContext/QueryContext), `cp.CreateRun/SetRunStatus`, `Runtime.Open`, `assembleSessionOptions`, `configCrypto`, `writeJSON/writeError`
- **신규 외부 의존 금지** — cron 파서도 자체 구현

### Anti-patterns (전 Phase 공통)

- ❌ `/v1`·`/api` 기존 시맨틱 변경 금지 — 웹훅은 `/v1/webhooks/*` 새 표면
- ❌ 서명 검증 전 body 파싱/신뢰 금지; `==` 문자열 비교 금지(`hmac.Equal`만)
- ❌ 웹훅 핸들러에서 동기적으로 run 실행 금지(데드라인 초과) — 저장 후 비동기
- ❌ 브라우저 authz(`AccountFrom`/`resolveProject`)를 웹훅에 요구 금지 — 시스템 액터로 우회
- ❌ robfig/cron 등 스케줄러 라이브러리 도입 금지
- ❌ Plan 04 범위(웹 UI 배선) 침범 금지 — 이 계획은 API+실행까지

### API 표면 규칙

`/v1/webhooks/{provider}` = inbound(서명 검증, 인증 미들웨어 없음) · `/api/automations/*`·`/api/integrations/*`·`/api/deliveries/*` = 브라우저(쿠키 authz) · `/v1/runs` = 프로그램 트리거(bearer).

---

## Phase 1 — 스키마: automations · webhook_sources · deliveries · api_keys

**변경 지점**: `internal/cp/schema.go` ddl 상수에 테이블 추가(멱등 `CREATE TABLE IF NOT EXISTS`), 신규 `internal/cp/automations.go`·`deliveries.go`·`apikeys.go` CRUD. run 테이블에 `automation_id TEXT`(nullable) 컬럼 + `trigger_source` 허용값 확장.

### 구현

1. **`trigger_source` 확장** (`runs.go:27-30,62-64`): `TriggerWebhook = "webhook"`, `TriggerCron = "cron"` 추가, 검증 목록에 포함. run 테이블에 `automation_id TEXT` 컬럼(어느 자동화가 만든 run인지), `trigger_ref`는 이미 존재(외부 참조: 이슈 URL·Sentry issue id).
2. **`webhook_source` 테이블**: id·org_id·project_id(nullable — org 스코프 가능)·provider(`sentry|github|generic`)·signing_secret_enc(configCrypto로 암호화)·created_at·last_delivery_at. 인바운드 URL은 `{provider}` + source id로 구성.
3. **`automation` 테이블**: id·org_id·project_id·name·enabled(0/1)·trigger_json(소스/이벤트/필터/dedup)·policy(`auto|gate_pr|gate_plan|gate_merge|gate_writes`)·playbook_json(프롬프트 템플릿·model·max_turns·cost_cap)·created/updated_at·rev. 필터/dedup/playbook은 JSON blob(구조는 Phase 2에서 파싱).
4. **`delivery` 테이블**: id·source_id·provider·received_at·signature_ok(0/1)·event_type·external_id(dedup 키: X-GitHub-Delivery 등)·payload_json·outcome(`run:<id>|dedup_drop|filter_drop|unsigned|no_match`)·automation_id(nullable). 인덱스: `(source_id, received_at)`, `(external_id)` unique-ish(dedup 조회).
5. **`api_key` 테이블**: id·org_id·name·key_hash(sha256)·scopes_json(`runs:write`/`runs:read`/`usage:read`)·created_at·last_used_at·revoked_at. `/v1/runs` bearer 인증용(대시보드 API 키 발급).
6. CRUD 파일들: cp 규약(Rebind/Now/dialect-neutral) 그대로. `forEachDialect` 테스트로 CRUD + 제약.

### 참조 패턴

- 테이블 추가: `schema.go`의 기존 `config_*` DDL 블록 스타일 복사
- CRUD: `internal/cp/runs.go` 전체(Rebind·검증·기본값·타임스탬프 스탬핑)
- 암호화 저장: `crypto.go` `Encrypt/Decrypt` + config_env secret 저장 방식(`config.go`)

### 검증 체크리스트

- [ ] `go build ./... && go vet ./internal/cp/...`
- [ ] `go test -race ./internal/cp/...` — 신규 CRUD 양방언(SQLite + `TEST_DATABASE_URL` Postgres)
- [ ] `CreateRun`에 `trigger_source="webhook"`/`"cron"` 허용, 잘못된 값 거부 테스트
- [ ] signing_secret이 평문으로 저장되지 않음(암호화 왕복 테스트)
- [ ] delivery external_id dedup 조회 인덱스 동작

### Anti-pattern 가드

- run 테이블 기존 컬럼 시맨틱 변경 금지(추가만); JSON blob에 스키마를 과설계하지 말 것(Phase 2 파서가 계약 정의)

---

## Phase 2 — 서명 검증 + delivery 저장 + inbound 핸들러 (`/v1/webhooks/{provider}`)

**핵심 계약**: 핸들러는 **raw body 읽기 → 서명 검증 → delivery 저장 → 즉시 2xx**. run 생성은 Phase 3의 비동기 라우터가 delivery를 소비.

### 구현

1. **신규 `internal/api/webhooks.go`**:
   - `handleWebhook(provider)` — `body, _ := io.ReadAll(r.Body)` **먼저**, source 조회(URL의 source id 또는 provider 기본), signing_secret 복호화, provider별 검증기 호출.
   - 검증기(provider별, 각 ~30줄): GitHub `verifyGithub(body, secret, header)` = `hmac.Equal(mac, hexDecode(strings.TrimPrefix(sig,"sha256=")))`; Sentry `verifySentry(body, secret, header)` = raw HMAC hex; Generic `verifyGeneric(body, secret, tHeader)` = Stripe식 `t + "." + body`, 5분 tolerance(`crypto/subtle`/`hmac.Equal`).
   - 검증 실패 → delivery에 `signature_ok=0, outcome="unsigned"` 기록 후 **202**(무시하되 로그 — 시안 `/webhooks/*` deliveries 로그의 ✕ UNSIGNED). 성공 → delivery 저장 후 **200**, 비동기 채널에 delivery id enqueue.
2. **이벤트/external_id 추출**: provider별 헤더 파싱(GitHub `X-GitHub-Event`+`X-GitHub-Delivery`, Sentry `Sentry-Hook-Resource`+`Request-ID`). payload에서 최소 필드(이슈 번호·에러 id·라벨)만 얕게 파싱(전체 신뢰 아님).
3. **마운트**: `main.go`에서 `/v1/webhooks/`를 webhook 핸들러로(인증 미들웨어 없음 — OAuth callback 선례 `api.go:164-167`처럼 서명이 인증). server의 mux가 아니라 api 패키지에 두되 bearer 불필요.
4. **비동기 큐**: `serve()` 수명주기에 delivery id 채널 + 워커 goroutine(`baseCtx` 취소로 종료). 재시작 후 미처리 delivery(outcome NULL) 재적재 — 부팅 시 스캔.

### 참조 패턴

- 인증 없는 라우트 마운트: `api.go:164-167`(OAuth callback)
- HMAC: 웹 리서치 §4 (`hmac.New`/`hmac.Equal`) — Go docs 예제 그대로
- delivery 저장: Phase 1 `deliveries.go` CRUD

### 검증 체크리스트

- [ ] GitHub 실제 서명 벡터로 검증 성공/위조 실패(테스트에 알려진 secret+body+expected sig)
- [ ] Sentry raw-body HMAC 왕복; Generic Stripe식 t=,v1= + 만료 timestamp 거부(5분+1초)
- [ ] 위조 서명 → 202 + delivery `signature_ok=0`; 정상 → 200 + delivery 저장 + 큐 enqueue
- [ ] 핸들러가 body 파싱 **전에** 검증하는지 코드 리뷰(raw bytes 사용)
- [ ] 데드라인: 핸들러가 run 생성을 동기로 하지 않음(큐만) — `go test`로 즉시 반환 확인
- [ ] `go test -race ./internal/api/...`

### Anti-pattern 가드

- 검증 전 `json.Decode` 금지; `hmac.Equal`만(문자열 `==` 금지); 워커가 `baseCtx` 취소를 존중

---

## Phase 3 — dedup + 필터 라우팅 + headless run 생성 (시스템 액터)

**흐름**: delivery(검증됨) → dedup(external_id/fingerprint × window) → 매칭 automation 필터 평가 → headless run 생성(Fork + assembleSessionOptions + Open + CreateRun). 시안 Automations 탭의 트리거→필터→dedup→playbook을 실행.

### 구현

1. **dedup** (`internal/api/automations.go`): automation의 `trigger_json.dedup`(`field/window` 예 `fingerprint/24h`) 기준으로, 같은 키의 최근 delivery가 window 내 존재하면 `outcome="dedup_drop"`. GitHub는 `X-GitHub-Delivery`가 redeliver 시 불변이라 재전송 자연 무시.
2. **필터 평가**: `trigger_json.filters`(key/op/value 리스트, op ∈ `=` `≥` — 시안 `level ≥ error`, `votes ≥ 5`, `project = web-app`)를 payload에서 추출한 값에 AND 평가. 불일치 → `outcome="filter_drop"`. 매칭 automation 없음 → `no_match`.
3. **시스템 액터로 run 생성** — 브라우저 authz 우회:
   - automation의 project_id로 직접 project row 조회(멤버십 검사 없음 — 서명이 인가). `handleCreateSession`의 시퀀스를 재사용하되 `AccountFrom` 대신 automation 소유권으로.
   - Fork(project, newSid, repoBound) → `assembleSessionOptions(ctx, project)` + playbook 주입(프롬프트 템플릿에 payload 변수 바인딩 `{{issue.title}}` 등, `System`/`Context`/`MaxSteps`/`Model` override) → `rt.Open(ctx, "default", opts)`.
   - `CreateRun(trigger_source="webhook", automation_id, trigger_ref=외부 URL, status=running)`. delivery.outcome=`run:<id>`.
   - 첫 입력: playbook 프롬프트를 `SubmitTurn`으로 주입(세션이 즉시 작업 시작).
4. **정책 게이트**: automation.policy를 SessionOptions의 승인 정책에 매핑(`gate_pr` 등) — 기존 hitl approver 경로 재사용. `auto`는 게이트 없음.
5. **run 마감**: 기존 `onSessionEnd`가 자동 처리(session→idle, run→succeeded, usage). webhook run도 동일 훅.

### 참조 패턴

- run 생성 시퀀스: `sessions.go:149-207`(Fork→assemble→Open→CreateRun) — authz 부분만 시스템 액터로 교체
- 프롬프트 주입: `assembly.go`의 System/Context 조립 + `SubmitTurn`(runtime.go)
- 정책→approver: 기존 hitl 배선(server.go handleCreate의 approver)

### 검증 체크리스트

- [ ] fake Runtime E2E: 서명된 GitHub `issue.labeled` delivery → 필터(`label=agent-fix`) 통과 → `rt.Open` 호출(opts에 playbook 프롬프트/project cwd 확인) → run row(webhook, running, automation_id)
- [ ] dedup: 같은 external_id 2회 → 2번째 `dedup_drop`, run 1개만
- [ ] filter_drop: `level=warning`이 `level ≥ error` 필터에 걸러짐
- [ ] no_match: 매칭 automation 없는 delivery
- [ ] onSessionEnd로 webhook run이 succeeded 마감
- [ ] `go test -race ./internal/api/...`

### Anti-pattern 가드

- 시스템 액터가 project 스코프를 넘지 않도록(automation.project_id로만); payload 변수 바인딩 시 주입 값 이스케이프(프롬프트 인젝션 인지 — 최소 필드만); Server.Open 로직 중복 금지(기존 경로 재사용)

---

## Phase 4 — cron 트리거 + `/v1/runs` 프로그램 API + 관리 라우트

### 구현

1. **cron 스케줄러** (`internal/api/cron.go` + 자체 파서 `internal/api/cronspec.go`):
   - 5필드 파서(`*` `a` `a-b` `*/n` `a-b/n` 콤마 리스트 → uint64 마스크; `@hourly/@daily/@weekly`; dom/dow OR 규칙). ~200줄, 외부 의존 0.
   - `serve()`에서 goroutine: enabled인 cron automation들의 next-fire를 `time.Timer`로(Ticker 아님). 발화 시 Phase 3의 run 생성 경로 직접 호출(delivery 없이 `trigger_source="cron"`).
   - `baseCtx` 취소로 종료; automation 변경 시 리로드(간단히 60s마다 재조회 또는 변경 시그널).
2. **`/v1/runs` 프로그램 트리거** (bearer = api_key): `POST /v1/runs {project, prompt, model, costCap, maxTurns, policy}` → Phase 3 run 생성 경로(`trigger_source="api"`). `GET /v1/runs/:id`(폴링), `GET /v1/runs?automation=` (이력). 시안 Integrations 탭 "Public API surface".
3. **관리 라우트** (`/api/*`, 쿠키 authz — 매니저 게이트):
   - automations CRUD(`GET/POST/PATCH/DELETE /api/orgs/{org}/automations`, `/{id}`), enable/disable
   - webhook sources CRUD + 시크릿 회전(`POST /api/.../sources`, endpoint URL·마스킹된 secret·ROTATE)
   - deliveries 조회(`GET /api/.../deliveries` — 시안 로그 컬럼: 시각·소스·이벤트·outcome), 필터
   - **dry-run**(`POST /api/automations/dry-run`): 저장된 지난 N일 delivery에 규칙 재생 → `{received, filter_dropped, would_fire, latest_match}` (시안 Dry run 패널)
   - api_keys 발급/폐기(`POST/DELETE /api/orgs/{org}/keys`)

### 참조 패턴

- cron 파서: 웹 리서치 §5(5필드 시맨틱, dom/dow OR, `time.Timer`)
- 프로그램 API bearer: `server.go:893-901` authTenant 패턴을 api_key 조회로
- 관리 CRUD: `internal/api/config.go`(descriptor-driven CRUD + 매니저 게이트)의 스타일

### 검증 체크리스트

- [ ] cron 파서 단위 테스트: `0 3 * * *`, `*/15 * * * *`, `@daily`, dom/dow OR 케이스, 잘못된 spec 거부
- [ ] cron next-fire 계산 정확성(고정 기준 시각 주입 — `Date.now` 회피, 파라미터로)
- [ ] `/v1/runs` api_key 인증(유효/무효/폐기/scope 부족), run 생성 + 폴링
- [ ] dry-run이 저장된 delivery로 정확한 카운트 산출
- [ ] automations/sources/deliveries/keys CRUD authz(비매니저 403, 비멤버 404)
- [ ] 시크릿 회전 후 이전 시크릿 서명 거부
- [ ] `go test -race ./internal/api/...`

### Anti-pattern 가드

- robfig/cron 도입 금지(자체 파서); cron goroutine이 패닉으로 서버를 죽이지 않도록 recover; `time.Now()` 직접 호출을 파서 테스트에서 회피(주입)

---

## Phase 5 — 최종 검증 + 문서

1. **전체 테스트**: `go test -race ./...`, `go vet ./...`, `gofmt -l` 클린
2. **E2E 실통합**(real `server.Server` + fake engine): 서명된 delivery POST → 워커가 run 생성 → onSessionEnd 마감까지 in-process 왕복(`integration_test.go` 패턴)
3. **cron E2E**: 1초 인터벌 automation 등록 → 발화 → run 생성 관측(테스트용 짧은 스케줄)
4. **재시작 복구**: 미처리 delivery(outcome NULL)가 재기동 후 재적재되는지 리허설
5. **anti-pattern grep**: 서명 검증 전 `json.` 없음, `hmac.Equal` 사용 확인, robfig/cron import 0
6. **문서**: `docs/webhooks.md`(provider별 endpoint·서명 헤더·이벤트·필터 문법·dedup·정책·재시도 없음 계약), `docs/architecture.md`에 트리거 계층 추가, `.env.example`에 필요 시 신규 var(대부분 DB 저장이라 env 최소)
7. **Plan 04 연결 표기**: 웹 UI(Automations/Integrations 탭 배선), Sentry event_alert 스택트레이스 fetch, GitHub App PR 실전송(Plan 02 U6 잔여)과의 접점 명시

---

## 리스크 & 미확인 (리서치 플래그)

| 항목 | 내용 | 완화 |
|---|---|---|
| Sentry 서명 raw vs JSON.stringify | 문서 샘플이 JS 재직렬화 — Go raw 바이트와 다를 수 있음 | raw HMAC 먼저, 실 딜리버리로 경험 검증; 실패 시 대체 검증 경로 문서화 |
| Sentry 재시도 미문서 | 재전송 보장 없음 | delivery 내구 저장 + 자체 재처리(부팅 스캔)로 carrier가 책임 |
| 스택트레이스 부재(issue.created) | 메타데이터만 옴 | event_alert 리소스 권장(스택 포함) 또는 Sentry API fetch(Plan 04) |
| 프롬프트 인젝션 | 외부 payload가 프롬프트에 바인딩 | 최소 필드만·이스케이프·게이트 정책 기본 on(gate_pr) 권장 |
| cron 파서 자체 구현 버그 | DST·dom/dow OR 등 함정 | 표준 케이스 테이블 테스트, 기준 시각 주입, recover 가드 |
| 데드라인 초과 | 동기 처리 시 GitHub 10초/Sentry 1초 초과 | 저장 후 비동기 큐(Phase 2 계약), 핸들러 즉시 반환 테스트 |
