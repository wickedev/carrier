# Plan 01 — 영속화 리팩터링 (컨테이너/Helm 배포의 전제)

> 목표: (1) 볼륨 마운트 가능한 데이터 디렉토리 + Run 엔티티 영속화, (2) BFF `DATABASE_URL` 이원화(PGlite 임베디드 기본 / 외부 Postgres 옵션), (3) 재시작 후 세션·run 복구.
> 각 Phase는 독립된 새 컨텍스트에서 실행 가능하도록 자기완결적으로 작성됨. Phase 순서대로 실행한다.

---

## Phase 0 — 사실관계 (Documentation Discovery 결과, 코드 확인 완료)

### Go 런타임 (확정 사실)

| 사실 | 근거 |
|---|---|
| Store 인터페이스: `Append / History / Messages / PutReplacement / GetReplacement / Index()` | `internal/store/store.go:102-125` |
| FileStore 레이아웃: `<root>/sessions/<sid>/log.jsonl`, `repl.json`, `<root>/index.json` | `internal/store/file.go:18-26,65-78` |
| 스토어 루트가 **하드코딩**: `filepath.Join(os.TempDir(), "carrier", "sessions")` | `cmd/carrier/main.go:138` |
| Seq는 세션별 단조 증가, **재기동 후 디스크에서 복구됨** (이미 동작) | `file.go:190-202`, `file_test.go:421-446 (TestSeqContinuesAcrossReopen)` |
| 재시작 시 세션 재가동 로직 **없음** — 파일은 남지만 Flight는 orphan | `buildRuntime` (main.go:137-175)에 재가동 루프 부재 확인 |
| `Store.Messages()` = 로그→메시지 프로젝션, **Flight resume용으로 이미 존재** | `file.go:217-223`, `store.go:137-165` |
| SSE 재접속 replay는 이미 Store 기반 (checkpoint까지 절단) | `server.go:528-614 (handleEvents)`, `file.go:204-214` |
| Run 엔티티 **없음** (grep 확인) | `grep "type.*Run\b"` 무결과 |
| 스펙이 이미 요구: "런타임 인스턴스는 무상태, 내구 상태는 Store에" | `.kiro/specs/carrier/requirements.md` Requirement 8.6 |
| env 표면: `CARRIER_AUTH/ADDR/TOKEN/PLUGIN_CACHE` — 데이터 경로용 var 없음 | main.go:75,109,166,207,235 |
| 백그라운드 잡(JobRegistry)은 RAM 전용 — **이번 범위 밖** (세션 종료 시 소멸이 현재 계약) | `internal/subagent/jobs.go:93-148` |

### BFF (확정 사실)

| 사실 | 근거 |
|---|---|
| Drizzle ORM v0.38.2 + PGlite. `createDb({dataDir})` → `new PGlite(dataDir)` → `pg.exec(DDL); pg.exec(MIGRATIONS)` | `src/db/client.ts:213-218` |
| **`DATABASE_URL`이 PGlite 디렉토리 경로로 오용됨** — `postgres://` 문자열이 오면 깨짐 | `config.ts:39` → `app.ts:34` |
| 쿼리 표면 ~53 call sites, 전부 Drizzle 빌더 (raw SQL 없음, PGlite 전용 기능 없음, 확장 없음) | 탐사 보고 §6 |
| DDL/MIGRATIONS는 인라인 상수, 매 부팅 시 멱등 실행 | `client.ts:12-206` |
| `ensureCarrierSession`: stale carrier 세션을 **새 세션 생성으로 치유** (single-flight 중복 방지 포함) — 단 대화 이력은 유실됨 (새 sid = 새 log) | `routes/projects.ts:77-157` |
| 테스트: in-memory PGlite (`createDb()` 무인자), 하니스 `test/harness.ts:249-430`, 마이그레이션 수렴 테스트 존재 | `test/db-migration.test.ts` |
| `workspaceRoot` 기본값도 tmpdir | `config.ts:51` |

### Allowed APIs (이 계획에서 쓰는 것 — 발명 금지)

- Go: `store.NewFileStore(root string)`, `Store` 인터페이스 기존 메서드, `flight.Config{Store: …}`, `server.SessionOptions`
- BFF: `drizzle(pg, {schema})` (`drizzle-orm/pglite`), `drizzle(pool, {schema})` (`drizzle-orm/node-postgres`), `pg.Pool`, Drizzle `pgTable()`
- node-postgres는 simple query 프로토콜로 멀티 스테이트먼트 문자열 실행 가능 → 기존 DDL 상수 재사용 가능

### Anti-patterns (하지 말 것)

- ❌ Flight/Tower/hub의 in-memory 상태를 직렬화하려 들지 말 것 — 스펙 계약은 "로그에서 재구성"(Req 8.3)이다
- ❌ Store 인터페이스에 새 메서드를 임의 추가하지 말 것 (Phase 2의 명시된 확장 제외)
- ❌ BFF 쿼리 call site 53곳을 건드리지 말 것 — 변경은 `client.ts` 인스턴스화 지점 1곳
- ❌ drizzle-kit 마이그레이션 체계로의 전환은 이번 범위 밖 (인라인 DDL 멱등 실행 유지)
- ❌ `os.Getenv` 산재 추가 금지 — Phase 1에서 만드는 경로 해석 함수 하나로 수렴

---

## Phase 1 — Go: `CARRIER_DATA_DIR` 도입 (볼륨 마운트 가능 경로)

### 구현

1. `cmd/carrier/main.go`에 경로 해석 함수 추가:
   ```go
   // dataDir returns the durable data root.
   // CARRIER_DATA_DIR > (legacy) os.TempDir()/carrier — legacy 사용 시 경고 로그.
   func dataDir() string
   ```
2. `main.go:138`의 `store.NewFileStore(filepath.Join(os.TempDir(), "carrier", "sessions"))` 를
   `store.NewFileStore(filepath.Join(dataDir(), "sessions"))` 로 교체. FileStore 자체는 무변경.
3. 기동 로그에 실효 데이터 경로 1줄 출력 (컨테이너 디버깅용).
4. `.env.example`에 `CARRIER_DATA_DIR=/data` 예시 + 주석 추가.

### 참조 패턴

- env 읽기 스타일: `main.go:207` (`CARRIER_ADDR`)의 default-fallback 패턴을 그대로 복사
- FileStore 생성: `internal/store/file_test.go:15-22`의 `newStore` 패턴

### 검증 체크리스트

- [ ] `CARRIER_DATA_DIR=$(mktemp -d) go run ./cmd/carrier serve` → `<dir>/sessions/` 아래 index.json 생성 확인
- [ ] 미설정 시 기존 경로 유지 + 경고 로그 (하위호환)
- [ ] `grep -rn "os.TempDir" cmd/ internal/server internal/store` → main.go의 legacy fallback 1곳만 잔존
- [ ] `go test ./internal/store/... ./internal/server/...` 통과

---

## Phase 2 — Go: 세션 resume API (재시작 후 이력 보존 재개)

**전략**: Flight를 되살리는 게 아니라(안티패턴), **기존 sid로 새 Flight를 만들어 Store에서 이력을 재구성**한다. 부품은 이미 있다 — `Store.Messages()`(file.go:217-223)와 세션별 Seq 디스크 복구(file.go:190-202).

### 구현

1. `server.SessionOptions`(server.go:45-61)에 `Resume string` 필드 추가 (재개할 기존 sid).
2. `handleCreate`(server.go:325-402): `Resume != ""`이면
   - `s.store.Index().Get(sid)` 로 존재 검증 → 없으면 404
   - Tower에 동일 sid의 live Flight가 있으면 409 (중복 재개 방지)
   - 새 sid 생성 대신 `sid = opts.Resume` 으로 Factory 호출 — Seq는 FileStore가 이어서 발급(이미 검증된 동작)
3. Flight 기동 시 이력 로드: factory(`cmd/carrier/session.go:27-270`)에서 `flight.Config`에 이미 Store가 들어가므로, Flight가 초기 메시지를 `Store.Messages(sid)`로 채우는 지점을 확인/연결 (Messages 프로젝션의 기존 소비처를 따라간다 — 발명 금지, 없으면 Config에 초기 메시지 주입 방식으로).
4. `GET /v1/sessions` 목록 핸들러 추가: `store.Index().List()` 를 그대로 DTO로 노출 (BFF가 재시작 후 살릴 세션을 찾는 용도).

### 검증 체크리스트

- [ ] 신규 테스트 `TestResumeAfterRestart` (server_test.go 패턴 복사: `newTestServer`→`createSession`→turn 발생→**서버/스토어 재생성(동일 root)**→`POST /v1/sessions {resume: sid}`→`openEvents`로 재접속): 재시작 전 레코드가 replay에 포함
- [ ] 동일 sid 이중 재개 → 409
- [ ] 존재하지 않는 sid 재개 → 404
- [ ] 기존 `TestReconnectReplaysHistory`(server_test.go:335-374) 무손상 통과
- [ ] `go test -race ./...` 통과

### Anti-pattern 가드

- Flight 내부 상태(진행 중 턴, approver 채널)를 복원하려 하지 말 것 — 재개는 "checkpoint까지의 대화 이력"만 계약(Req 8.3)

---

## Phase 3 — BFF: `DATABASE_URL` 이원화 (PGlite 기본 / Postgres 옵션)

**변경 지점은 정확히 1곳**: `src/db/client.ts:213-218`. 53개 쿼리 call site는 무변경.

### 구현

1. 의존성 추가: `pg` (+ `@types/pg`).
2. `client.ts`의 `createDb` 분기:
   ```ts
   export async function createDb(opts: CreateDbOptions = {}): Promise<Db> {
     const url = opts.dataDir; // 기존 시그니처 유지
     if (url?.startsWith("postgres://") || url?.startsWith("postgresql://")) {
       const pool = new pg.Pool({ connectionString: url });
       await pool.query(DDL);        // simple query: 멀티 스테이트먼트 OK
       await pool.query(MIGRATIONS);
       return drizzlePg(pool, { schema });
     }
     const pglite = url ? new PGlite(url) : new PGlite();
     await pglite.exec(DDL);
     await pglite.exec(MIGRATIONS);
     return drizzle(pglite, { schema });
   }
   ```
3. `Db` 타입을 두 드라이버의 공통 타입으로 정의 (`PgliteDatabase<typeof schema> | NodePgDatabase<typeof schema>` — call site들이 쓰는 빌더 표면은 동일하므로 타입 에러가 나는 곳만 공통 상위 타입으로 수렴).
4. `config.ts:39` 주석으로 계약 문서화: "URL 스킴이면 외부 Postgres, 경로면 PGlite 디렉토리, 미설정이면 in-memory".
5. graceful shutdown 시 `pool.end()` 훅 (index.ts).

### 검증 체크리스트

- [ ] 기존 vitest 전체 통과 (in-memory PGlite 경로 무변경)
- [ ] `db-migration.test.ts`의 수렴 테스트를 드라이버 파라미터화: `TEST_DATABASE_URL` 설정 시 실제 Postgres로도 동일 시나리오 실행 (미설정 시 skip)
- [ ] `docker run -e POSTGRES_PASSWORD=pw -p 5432:5432 postgres:16` + `DATABASE_URL=postgresql://…` 로 BFF 부팅 → 로그인/프로젝트 생성 smoke
- [ ] `grep -n "new PGlite" src/` → client.ts 안에서만

### Anti-pattern 가드

- 마이그레이션 러너 도입 금지 — 멱등 인라인 DDL 유지 (Phase 0 결정)
- pgvector 등 확장 추가 금지 — Context Engine은 별도 plan

---

## Phase 4 — BFF: Run 엔티티 영속화 (`run` 테이블)

**설계 결정**: Run은 컨트롤 플레인(BFF DB) 소유. Go 런타임은 세션만 안다(Req 8의 경계 유지). Run = 트리거→세션→결과를 묶는 이력 단위로, Operations 대시보드/이력 API의 데이터 기반.

### 구현

1. `schema.ts`에 `run` 테이블 추가 (기존 `session` 테이블 정의 스타일 복사 — schema.ts의 pgTable 패턴):
   - `id` PK, `project_id` FK, `session_id` FK(nullable — queued 단계엔 세션 없음)
   - `trigger_source` TEXT (`manual` | `api` — webhook 소스는 Plan 02에서 확장)
   - `trigger_ref` TEXT nullable (외부 참조: 이슈 URL 등)
   - `status` TEXT: `queued|running|awaiting_approval|succeeded|failed|aborted`
   - `created_at / started_at / finished_at`, `cost_usd` NUMERIC nullable, `outcome_json` TEXT nullable
2. `client.ts` DDL 상수에 `CREATE TABLE IF NOT EXISTS run …` 추가 (멱등).
3. 쓰기 경로 연결 (기존 라우트에 삽입, 새 트리거 계층은 만들지 않음):
   - `POST /projects/:id/sessions` (projects.ts:236 부근): run 행 생성(`manual`, `running`) 후 session과 연결
   - 세션 종료/오류 감지 지점(sessions.ts의 이벤트 relay에서 terminated 처리하는 곳)에 status 전이 + `finished_at` 기록
4. 읽기 API: `GET /projects/:id/runs` (목록, status 필터), `GET /runs/:id` — 기존 라우트 파일 패턴(projects.ts의 목록 핸들러) 복사.

### 검증 체크리스트

- [ ] 하니스로 세션 생성 → run 행 자동 생성 확인 (harness.ts `seedAccount` + 기존 프로젝트 생성 헬퍼 재사용)
- [ ] status 전이 테스트: running→terminated 이벤트 → `succeeded` + finished_at
- [ ] `GET /projects/:id/runs` 페이지네이션/필터 스냅샷
- [ ] Postgres 모드(`TEST_DATABASE_URL`)에서도 동일 테스트 통과

### Anti-pattern 가드

- Go 런타임에 Run 개념을 넣지 말 것 — 세션 경계 유지
- webhook/automation 필드를 미리 과설계하지 말 것 (trigger_source enum 확장만 열어둠)

---

## Phase 5 — 재시작 복구 통합: `ensureCarrierSession`이 resume 우선 사용

### 구현

1. `deps.carrier().createSession(...)` 클라이언트(carrier.ts)에 `resume` 파라미터 추가 (Phase 2 API 대응).
2. `ensureCarrierSession`(projects.ts:77-157) 수정 — 기존 single-flight 구조는 그대로 두고 생성 호출만 교체:
   - `staleId`(기존 carrier sid)가 있으면 먼저 `createSession({resume: staleId, cwd, …cfg})` 시도
   - 404(런타임 스토어에 없음 — 볼륨 유실 등)면 현행 신규 생성으로 폴백
   - 성공 시 carrier_session_id는 동일 값 유지(재기록 불필요하나 멱등 update는 무해)
3. `workspaceRoot` 기본값은 유지하되 `.env.example`에 `WORKSPACE_ROOT=/data/workspaces` 배포 권장값 문서화.

### 검증 체크리스트

- [ ] E2E: BFF+런타임 기동(공유 `CARRIER_DATA_DIR`) → 세션 대화 → **런타임만 재시작** → `/input` 재호출 → ensureCarrierSession이 resume 경로 사용, 클라이언트 SSE replay에 재시작 이전 대화 포함
- [ ] 런타임 데이터 볼륨을 지운 경우 → 신규 생성 폴백 동작 (기존 계약 무손상)
- [ ] 기존 ensureCarrierSession 동시성 테스트(있다면) 통과 — single-flight 로직 무변경 확인

---

## Phase 6 — 최종 검증 & 문서화

1. **전체 테스트**: `go test -race ./...`, `pnpm -C web test`, typecheck
2. **Anti-pattern grep**:
   - `grep -rn "os.TempDir" cmd/ internal/` → Phase 1 fallback 1곳만
   - `grep -rn "new PGlite" web/apps/bff/src/` → client.ts만
3. **재시작 시나리오 수동 리허설** (compose 예행): 로컬에서 `CARRIER_DATA_DIR`·`DATABASE_URL(경로)`·`WORKSPACE_ROOT`를 한 디렉토리 밑에 두고 런타임/BFF 재시작 → 세션 목록·이력·run 이력 생존 확인
4. **문서**: `docs/persistence.md` 신규 — 데이터 디렉토리 레이아웃, env 계약(`CARRIER_DATA_DIR`, `DATABASE_URL` 이원 해석, `WORKSPACE_ROOT`), 재시작 복구 계약(무엇이 복구되고[대화 이력·run 이력] 무엇이 아닌지[진행 중 턴·백그라운드 잡·승인 대기 채널]). `.env.example` 갱신.
5. **후속 plan 연결 표기**: Plan 02(webhook ingress)가 `run.trigger_source` 확장과 delivery 저장을 이어받음. 백그라운드 잡 영속화는 명시적 비범위로 기록.

---

## 리스크 & 결정 대기

| 항목 | 내용 | 완화 |
|---|---|---|
| Flight의 이력 로드 방식 | `Store.Messages()`의 기존 소비 경로가 Flight 내부인지 확인 필요 (Phase 2.3) — 다르면 Config 주입으로 우회 | 구현 전 30분 확인 태스크, 발명 금지 원칙 |
| Drizzle 이중 드라이버 타입 | `Db` 유니온 타입이 일부 call site에서 타입 협착 에러 가능 | 공통 상위 타입 별칭으로 수렴, 런타임 무영향 |
| 진행 중 턴의 유실 | 재시작 시 마지막 미완 턴은 사라짐 — 계약상 허용(Req 8.3) | persistence.md에 명시, 이후 turn-level WAL은 별도 plan |
