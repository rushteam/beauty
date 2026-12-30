# contrib/sqldb —— database/sql 读写分离 + OTel(独立模块)

给 `database/sql` 提供**主从读写分离**与 **OTel 埋点**。和 **sqlc** 生成的代码天然配合(sqlc 的
`Queries` 接受 `DBTX` 接口,本模块的 `Writer()`/`Reader()` 正是 `DBTX`),也可用于 sqlx / 手写 SQL。
独立模块,不 import beauty 核心。

```bash
go get github.com/rushteam/beauty/contrib/sqldb@latest
```

> 可运行样例(sqlite 免真库):[`example/`](example)(sqlc + 读写分离)、
> [`example/outbox/`](example/outbox)（事务性发件箱与中断重投）、
> [`example/receipt/`](example/receipt)（事务内幂等回执与重放）。

## 配合 sqlc(推荐:显式读写句柄)

```go
import (
    _ "github.com/go-sql-driver/mysql" // 自行空导入驱动
    "github.com/rushteam/beauty/contrib/sqldb"
    "yourapp/db" // sqlc 生成的包,含 db.New(DBTX) *Queries
)

sdb, _ := sqldb.Open(sqldb.Config{
    Driver:      "mysql",
    PrimaryDSN:  "user:pass@tcp(primary:3306)/app?parseTime=true",
    ReplicaDSNs: []string{"user:pass@tcp(replica:3306)/app?parseTime=true"}, // 可多个,轮询
    MaxOpenConns: 50,
})
defer sdb.Close()

readQ  := db.New(sdb.Reader()) // 读走副本
writeQ := db.New(sdb.Writer()) // 写走主库

u, _ := readQ.GetUser(ctx, id)
_    = writeQ.CreateUser(ctx, params)

// 事务(在主库上开):
tx, _ := sdb.Primary().BeginTx(ctx, nil)
q := writeQ.WithTx(tx)
// ... q.XxxContext(ctx, ...)
tx.Commit()
```

## 自动路由(带 SQL 意图嗅探)

`sdb.RW()` 返回一个自动路由的 `DBTX`:`Exec`→主库;`Query`/`QueryRow` 先按 **SQL 意图**判定——
含**写意图**(写动词开头、`RETURNING`、`FOR UPDATE`/`FOR SHARE`、数据修改 CTE)自动走主库,否则走副本。
传给 `db.New(sdb.RW())` 即可"一个 Queries 走两边":

```go
q := db.New(sdb.RW())
q.GetUser(ctx, id)                 // 纯 SELECT → 副本
q.GetUserForUpdate(ctx, id)        // SELECT ... FOR UPDATE → 自动走主库
row, _ := q.InsertReturning(ctx, p)// INSERT ... RETURNING → 自动走主库
q.GetUser(sqldb.Primary(ctx), id)  // 读己之写:显式强制主库
```

嗅探是**保守启发式**:拿不准偏向主库(牺牲读分流、保正确;"写→副本"是危险失败,"读→主库"
只是少分流)。它能挡住 `RETURNING`/`FOR UPDATE` 这类常见坑,但 SQL 启发式**无法 100% 覆盖**
所有写法(藏在字符串/注释里的关键字会误判为主库——方向安全)。**需要确定性保证时,用显式
`Writer()`/`Reader()`**,那是唯一的 correct-by-construction 路径。

## 能力

- **读写分离**:`Writer()`(主)/`Reader()`(副本轮询,无副本回退主)/`Primary()`(拿 *sql.DB 开事务/迁移)。
- **OTel**:默认经 `XSAM/otelsql` 埋点——命令级 trace + DB stats metrics(用 beauty telemetry 的全局
  Provider,未配 no-op)。`DisableTracing`/`DisableMetrics` 关。
- **连接池**:`MaxOpenConns`/`MaxIdleConns`/`ConnMaxLifetime`(默认 1h)/`ConnMaxIdleTime`。
- **健康**:`Ping(ctx)`(探主 + 所有副本)。

## DB 弹性(熔断 + 舱壁)

> 完整文档:[docs/db-resilience.md](../../docs/db-resilience.md)(含 GORM / Bun 用法)。

针对 **锁等待超时(1205) → 连接池耗尽 → 全站雪崩** 类故障,可在 DBTX 层套可选保护。
**读写应分别包装**,避免写热点误伤读路径:

```go
writeQ := db.New(db.ResilientWriter(sqldb.DefaultWriteResilience(db.Primary())))
readQ  := db.New(db.ResilientReader(sqldb.DefaultReadResilience(db.Primary())))

// 或手动:
write := sqldb.WithResilience(db.Writer(), sqldb.PathResilience{
    Breaker: &sqldb.BreakerSettings{Threshold: 0.3, MinRequests: 5},
    MaxConcurrent: 20, // 写并发舱壁(可选)
    Pool: db.Primary(), // 池满 + WaitCount 增长时快速失败
})
```

能力:

- **熔断**:1205/1213/deadline/连接错误计入失败率,超阈快速返回 `ErrCircuitOpen`
- **舱壁**:`MaxConcurrent` 限制同时在途 SQL(主要覆盖 Exec/Query)
- **池饱和**:`InUse == MaxOpen` 且等待数增长时返回 `ErrPoolSaturated`

`QueryRow` 因标准库在 `Scan` 才发 SQL,仅做熔断/池检查(不做舱壁持有)。
根因(热点行同步写)仍需业务层异步/批量/节流。

## 边界

不 import 数据库驱动(使用方空导入 mysql/pgx/sqlite);建模、迁移、查询 SQL(交给 sqlc)在使用方。
`.sql` → Go 代码用 sqlc CLI 生成(`sqlc generate`),本模块只提供其运行时所需的读写分离 DBTX。
端到端(真库 + 主从复制)请在具备环境验证;单测用两个内存 sqlite 库验证路由落点。

## 可组合的持久化机制

以下子包使用 `database/sql`，提供 SQLite 和 PostgreSQL 的 `Schema`，由调用方执行迁移并决定调度方式。可直接传入 `sqldb.DB.Primary()` 或自己的写库连接。多个实例使用同一数据库时，请保持系统时钟同步。

### 上传会话

`uploadsession.New(db, scope)` 管理一个对象命名空间。每次上传分配独占 key，用 `Create` 登记会话后再签发凭证。用 `Get` 读取会话及调用方数据来做访问检查。调用 `Confirm` 时，在 `verify` 回调里用对象存储的 `Stat` 等操作核验。`publish` 回调可在同一事务里提交数据库记录、写增量日志或登记任务。重复确认会返回已确认状态。

`ExpiredIDs` 分页扫描到期会话，`Cleanup` 加锁后重新检查是否仍待回收。回收回调须幂等，确认和回收回调均应使用有界的上下文，因为回调期间持有写锁。终态记录保留用于确认重试和 key 去重。调用方归档这些记录时须继续确保 key 不会被新会话复用。

凭证有效期应落在会话有效期内。对于直接写入最终 key 的单次 PUT，使用支持条件写入的存储和 `IfAbsent`。清理截止时间应给尚在传输的请求留出余量。需要处理晚到写入时，可为上传暂存区设生命周期规则，并将确认对象保存在独立的最终位置。

### SQL 任务队列

`sqlqueue.New(db, name)` 可通过 `Enqueue(ctx, tx, job)` 随调用方事务登记任务。worker 使用 `Claim` 获取租约，必要时用 `Renew` 续租。成功后调用 `Ack`，失败可用 `Retry` 设置下次认领时间。进程退出后，到期的任务可被重新认领。旧租约不能结算新租约下的任务。

执行语义为至少一次，处理端须幂等。轮询间隔、租期、重试间隔、终止条件与并发数由调用方选择。SQLite 多连接使用时可由 DSN 配置 busy timeout，并按需重试锁竞争错误。

### 增量日志

`changefeed.Append` 与调用方的数据变更使用同一事务，有序记录更新和删除标记。客户端用 `Read` 传入上次成功处理的游标，应用完一页后保存 `Next`。`Prune` 按调用方指定的版本裁剪日志。遇到 `ErrCursorExpired` 时，服务端可在同一数据库快照事务内读取数据快照及 `Head`，供客户端从该版本继续同步。

应用也可配合 [`pkg/api/offlinesync`](../../pkg/api/offlinesync) 接收客户端积压的写操作。
