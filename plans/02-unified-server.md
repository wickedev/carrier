# Plan 02 — 통합 서버 (BFF → Go 단일 바이너리 + SPA)

> 결정 (2026-07-08): TS BFF(컨트롤 플레인)를 Go 서버로 흡수한다. 단일 바이너리 + `embed.FS` SPA,
> DB는 임베디드 SQLite 기본(modernc, CGO-free) / `DATABASE_URL=postgres://…` 외부 옵션. PGlite 폐기.
>
> **Plan 01과의 관계**: Phase 1(CARRIER_DATA_DIR, 커밋 9e8a75c)·Phase 2(resume API)는 유효, Phase 3–5는 이 문서로 대체.
> **효과**: BFF session row ↔ 런타임 Store의 이중 상태가 소멸 — 단일 프로세스에서 control-plane `session.id` == 런타임 sid.
> `ensureCarrierSession` 치유 로직은 "입력 도착 시 in-process resume"으로 대체된다.

## Phase 0 — 사실관계 (BFF 탐사 보고 기반, 검증 완료)

**포팅 대상 인벤토리** (`web/apps/bff/src/`):

| 영역 | 소스 | 내용 |
|---|---|---|
| DB | `db/client.ts:12-206`, `db/schema.ts` | 인라인 멱등 DDL + MIGRATIONS, 20개 테이블 (account, org, membership, github_installation, project, session, permission_rule, config_agent/skill/mcp/context/hook/env/model_params, plugin_publisher, plugin, plugin_version, plugin_install, org_plugin_allowlist). **모든 PK가 TEXT id** — SERIAL 없음 → SQLite/Postgres 양쪽 호환 쉬움. 부분 유니크 인덱스 1개(`account(email) WHERE password_hash IS NOT NULL`) — 양쪽 다 지원 |
| 인증 | `auth/`, `crypto.ts` | GitHub OAuth + 서명 쿠키 + dev login 시드 (`DEV_USER_EMAIL/PASSWORD`) |
| 라우트 | `routes/` | auth, me, orgs(멤버십·플러그인·config), projects(생성=provisionBase, sessions), sessions(input·events SSE relay·tree/file/diff·approvals), github, marketplace |
| 워크스페이스 | `workspace/workspace.ts:1-151` | `projects/<id>/base`(clone 또는 git init) + `projects/<id>/wc/<sessionId>`(worktree add 또는 cp -a). 정리 로직 없음(알려진 갭) |
| 세션 치유 | `routes/projects.ts:77-157` | ensureCarrierSession — 통합 후 **폐기 대상** |
| 플러그인 | `plugin-artifacts.ts`, `plugin-attest.ts` | 아티팩트 저장 + ed25519 서명 검증 (Go `crypto/ed25519`로 등가) |
| 설정 조립 | `config-assembly.ts` | config_* 테이블 → 세션 옵션 조립 |
| 사용량 | `usage.ts` | UsageStore (in-memory) |

**Go 쪽 기존 자산**: `/v1` 기계 API(서버·SSE·replay), resume API(Plan 01 Phase 2), `CARRIER_DATA_DIR`,
세션 팩토리 `rt.newSession`(cmd/carrier/session.go:27-270) — 통합 후 컨트롤 플레인이 HTTP 대신 **직접 호출**.

**Allowed APIs**: `modernc.org/sqlite`(database/sql 드라이버), `github.com/jackc/pgx/v5/stdlib`(database/sql), `golang.org/x/oauth2` + `oauth2/github`, `crypto/ed25519`, `crypto/hmac`(쿠키 서명), `embed`(SPA). 새 외부 프레임워크 금지 — HTTP는 기존 stdlib `net/http` 패턴 유지.

**Anti-patterns (전 Phase 공통)**:
- ❌ ORM 도입 금지 — database/sql + 손 SQL (기존 BFF도 빌더 수준이었고 쿼리 표면 ~53개로 작음)
- ❌ `/v1` 기계 API의 시맨틱 변경 금지 — 컨트롤 플레인 라우트는 `/api/*`로 분리
- ❌ BFF와의 쿠키/스키마 하위호환 시도 금지 — 릴리스 전이므로 fresh start
- ❌ 이번 계획에서 webhook/automation 신규 기능 금지 (Plan 03 예정) — 포팅만

**API 표면 규칙**: `/v1/*` = 기계(bearer token, 기존 그대로) · `/api/*` = 브라우저(쿠키 인증, BFF 라우트의 이식처) · `/` = SPA(embed).

---

> **상태 (2026-07-08)**: U1–U6 전부 완료. 커밋 — U1 `0d3680c` (+fix `32f09e2`) ·
> U2 `e71c1f0` (+fix `6e5665b`) · U3a `ce38c78` (+fix `24c8fab`) · U3b `9f3488e` ·
> U4 `d9b4158` (+`2441c76`, `c9a8c85`, `42aa149`, `55141cf`) · U5 `0f6a026` ·
> U6a `cedf1f7` (API 표면 갭 마감) · U6b(BFF 삭제 + docs/architecture.md·persistence.md
> + .env.example 최종 + 재시작 리허설)는 이 문서 갱신과 같은 커밋.

## Phase U1 — 컨트롤 플레인 스토어 기반 (`internal/cp`) ✅ (0d3680c)

1. 새 패키지 `internal/cp`: `Open(databaseURL string) (*DB, error)` —
   - 빈 값 → SQLite 파일 `filepath.Join(dataDir(), "carrier.db")` (modernc, `_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)`)
   - `postgres://`·`postgresql://` → pgx stdlib
   - `:memory:` 지원 (테스트)
2. 스키마 포트: `db/client.ts:12-206`의 20개 테이블 DDL을 방언 중립 SQL로 이식(멱등 `CREATE TABLE IF NOT EXISTS` + 부팅 시 실행 — BFF 방식 유지). TIMESTAMP는 TEXT(RFC3339)로 통일(방언 차 회피). 부분 유니크 인덱스 포함.
3. 방언 차이는 `dialect` 스위치 하나로 국소화 (placeholders `?` vs `$1` — pgx stdlib은 `$n`: 쿼리 헬퍼에서 rebind).
4. 테스트: SQLite in-memory로 스키마 멱등성(2회 Open) + CRUD smoke, `TEST_DATABASE_URL` 설정 시 Postgres 동일 시나리오(미설정 skip). BFF의 `db-migration.test.ts:12-52` 시나리오(부분 인덱스 동작)를 Go 테스트로 이식.

검증: `go build/vet/test ./internal/cp/...` · 같은 파일 2회 Open 멱등 · grep `database/sql` 외 드라이버 직접 사용 없음.

## Phase U2 — 인증 포트 (`internal/cp/auth` + `/api/auth/*`) ✅ (e71c1f0)

1. 서명 쿠키 세션: `crypto.ts`의 의미를 Go로 (HMAC-SHA256, `CARRIER_COOKIE_SECRET` env, 미설정 시 랜덤+경고 — dev 편의).
2. GitHub OAuth: `golang.org/x/oauth2` + `GITHUB_CLIENT_ID/SECRET` (BFF와 같은 env 이름 유지). callback → account upsert(+personal org 자동 생성 — BFF `seedAccount` 시맨틱 참조) → 쿠키 발급.
3. Dev login: `DEV_USER_EMAIL/PASSWORD` 시드 + password 로그인 (부분 유니크 인덱스 계약 준수).
4. `/api/me`, 쿠키 인증 미들웨어(net/http 미들웨어 — 기존 server.go의 bearer 미들웨어 패턴 복사).

검증: httptest로 dev login → /api/me 왕복 · OAuth는 state/callback 단위 테스트(외부 호출 mock) · 쿠키 변조 → 401.

## Phase U3 — orgs/projects/sessions/run + 워크스페이스 포트 ✅ (U3a ce38c78 · U3b 9f3488e)

1. `workspace.ts:85-157` → `internal/cp/workspace.go`: provisionBase(clone/init), fork(worktree/cp). `WORKSPACE_ROOT` env 유지, 기본값은 `dataDir()/workspaces`로 변경(임시 디렉토리 탈출).
2. 라우트 포트(`/api/orgs/*`, `/api/projects/*`): BFF routes/orgs.ts·projects.ts의 동작 등가. 권한 검사(membership role)는 BFF authz 로직 이식.
3. **세션 통합(이 계획의 심장)**: `/api/projects/:id/sessions` 생성 시 —
   - cp DB에 session 행 기록 (id = 런타임 sid로 **동일**, carrier_session_id 컬럼 폐기)
   - in-process로 `rt.newSession`/Tower 기동 (HTTP 홉 없음)
   - `/api/sessions/:id/events`는 런타임 hub/store를 **직접** 구독해 SSE (relay 소멸; wire 포맷은 `/v1`과 동일 DTO — 웹 어댑터는 U5)
   - input 도착 시 Flight가 없으면 Plan 01 Phase 2의 resume 경로를 in-process로 호출 (ensureCarrierSession의 single-flight 의미는 sync.singleflight로 이식)
4. `run` 테이블 (Plan 01 Phase 4 스펙 이관): id·project_id·session_id·trigger_source(`manual|api`)·trigger_ref·status(`queued|running|awaiting_approval|succeeded|failed|aborted`)·created/started/finished_at·cost_usd·outcome_json. 세션 생성/종료 지점에 상태 전이. `GET /api/projects/:id/runs`, `GET /api/runs/:id`.

검증: httptest E2E — 로그인→org→project(빈 repo init)→session 생성→input(fake engine)→SSE 수신→**프로세스 재구성(동일 data dir) 후 input → resume 경로로 이력 보존** · run 행 전이 확인 · `-race`.

## Phase U4 — 플러그인 마켓플레이스 + config 조립 + usage 포트 ✅ (d9b4158)

1. plugin_* 5개 테이블 라우트 + 아티팩트 저장(`plugin-artifacts.ts` → dataDir()/plugins) + ed25519 검증(`plugin-attest.ts` 등가, Go crypto/ed25519).
2. `config-assembly.ts` → Go: config_* 테이블 → `server.SessionOptions` 조립 (U3 세션 생성에 연결).
3. usage: cp DB 테이블로 영속화(BFF는 in-memory였음 — 알려진 갭 해소), `GET /api/usage`.

검증: 마켓플레이스 publish→install→세션 생성 시 플러그인 로드 httptest · 서명 위조 → 거부 테스트(BFF attest 테스트 시나리오 이식).

## Phase U5 — SPA embed + 웹 클라이언트 재타깃 ✅ (0f6a026)

1. `web/apps/web`: API 베이스를 `/bff` → `/api`·`/v1`로 전환, BFF가 하던 camelCase 변환은 웹 쪽 어댑터 한 곳으로 이동 (기존 이벤트 타입 정의 재사용).
2. Go: `//go:embed` 로 `web/apps/web/dist` 서빙 (+ SPA fallback 라우팅). 빌드 파이프라인: `pnpm build` → `go build` (Makefile 또는 scripts/build.sh).
3. dev 모드: `scripts/dev.sh`를 "go run + vite dev(proxy → :8080)" 구성으로 갱신.

검증: `pnpm -C web/apps/web typecheck·test` · 빌드된 바이너리 단독 기동 → 브라우저 로그인·세션 대화 수동 스모크 · playwright e2e 재타깃 실행.

## Phase U6 — BFF 퇴역 + 문서 + 최종 검증 ✅ (U6a cedf1f7 · U6b 이 커밋)

1. e2e 통과 확인 후 `web/apps/bff` 삭제, workspace 설정·CI에서 제거.
2. 문서: `docs/architecture.md`(통합 서버: /v1 기계·/api 브라우저·SPA embed, 데이터 디렉토리 레이아웃 `$CARRIER_DATA_DIR/{sessions,carrier.db,workspaces,plugins}`), `docs/persistence.md`(복구 계약: 대화 이력·run 이력·설정은 복구 / 진행 중 턴·백그라운드 잡·승인 대기는 비복구), `.env.example` 최종.
3. 최종: `go test -race ./...` · `pnpm -C web test` · anti-pattern grep (`ensureCarrierSession` 잔존 0, `pglite` 잔존 0, `/bff` 참조 0) · 단일 바이너리 + `CARRIER_DATA_DIR` 재시작 리허설.

---

## 리스크

| 리스크 | 완화 |
|---|---|
| 포팅 범위가 큼 (라우트 ~7군, 20 테이블) | Phase당 커밋·검증 게이트, BFF 테스트 시나리오를 스펙으로 사용 |
| SQLite 동시성 (단일 writer) | WAL + busy_timeout, 쓰기 경로가 컨트롤 플레인 CRUD 수준이라 부하 낮음. 고부하는 Postgres 옵션 |
| SSE 직접 서빙 시 웹 이벤트 포맷 회귀 | U5에서 어댑터 단일화 + playwright e2e를 게이트로 |
| GitHub App/installation 흐름 검증 어려움 | 단위는 mock, 실 검증은 U6 수동 스모크 체크리스트에 명시 |
