package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/uptrace/bun"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/logging"
)

const (
	// pullExpiry 是持久拉取请求在 NATS 服务端的最长存活时间。
	pullExpiry = 10 * time.Second
	// pullHeartbeat 是持久拉取空闲时的服务端心跳间隔。
	pullHeartbeat = 3 * time.Second
)

// ErrShuttingDown 是处理函数 context 的取消原因：停止等待超时，任务已放回 JetStream。
var ErrShuttingDown = errors.New("queue: shutting down")

// dbTimeout 是写入失败任务、同步确认时单次数据库或 NATS 操作的超时。这些操作不使用 Run 的 context，
// 停止过程中仍能写回处理结果。
const dbTimeout = 30 * time.Second

// Worker 转发 queue_outbox 中已到期的任务，并处理已注册 topic 的任务。
//
// 转发：Topic.Publish 把任务写入 queue_outbox 表；Worker 通过 FOR UPDATE SKIP LOCKED 批量领取已到期的任务，
// 转发到 JetStream 并删除它们。多个 Worker 并行转发，互不冲突。
//
// 处理：每个 topic 一个 JetStream consumer，同一个应用的所有 Worker 共用它，每个任务只交给其中一个；
// 每个 Worker 通过持久拉取（Messages）消费，同时处理的任务不超过 topic 的并发数。处理函数返回 nil 时确认任务；
// 返回错误时由 JetStream 原生按退避时间延迟重投，次数用完或 IsPermanent 报告为 true 时转入失败任务表并同步确认。
// 处理期间每 Lease/3 延长一次租约。
//
// Run 的 ctx 取消后，先停止接收新任务和转发，再等待处理中的任务完成，最多等待 Config.ShutdownTimeout；
// 超时仍未完成的任务立即放回 JetStream，处理函数的 context 以 ErrShuttingDown 取消。Run 等全部处理函数返回之后才返回，
// 之后可以关闭数据库；不理会 ctx 的处理函数会让停止一直等下去。
//
//	w := queue.NewWorker(db, nc, cfg)
//	SendMail.Handle(w, mailer.Send)
//	err := w.Run(ctx)
type Worker struct {
	db        *bun.DB
	nc        *nats.Conn          // 应用的连接，Worker 不关闭它
	js        jetstream.JetStream // Run 开始时创建
	failed    *FailedJobs
	cfg       Config
	logger    *slog.Logger
	observers []Observer
	tracer    trace.Tracer // 为 nil 时不创建 span

	relayJobs metric.Int64Counter // 为 nil 时不记录

	mu       sync.Mutex
	handlers []*handler
	started  bool

	lifecycle sync.RWMutex   // 保护 stopping 和 inflight 的计数
	stopping  bool           // 在停止时置位，之后收到的任务直接放回
	inflight  sync.WaitGroup // 处理中的任务
	running   sync.WaitGroup // 处理任务的 goroutine，包括停止后直接放回任务的
	abandon   chan struct{}  // 停止等待超时，放回处理中的任务
}

// handler 是一个 topic 的处理函数和它的设置。
type handler struct {
	topic       string
	fn          func(ctx context.Context, payload []byte) error
	onDead      func(ctx context.Context, payload []byte, err error) error
	concurrency int
	maxAttempts int
}

// WorkerOption 调整 NewWorker 创建的 Worker。
type WorkerOption func(*Worker)

// WithLogger 指定记录队列转发和任务失败的日志器，默认使用 slog.Default()。
func WithLogger(logger *slog.Logger) WorkerOption {
	return func(w *Worker) {
		if logger != nil {
			w.logger = logging.Or(logger).With(logging.AttrComponent, "queue")
		}
	}
}

// NewWorker 创建 Worker。db 是发布任务的数据库，必须已执行 Migrations 中的迁移；nc 是 natsx.Connect 返回的连接，
// 可以与广播等组件共用，Worker 不关闭它；cfg 是 stream 和各 topic 的默认设置；
// 默认使用 slog.Default() 记录日志，可用 WithLogger 替换。db 或 nc 为 nil、cfg 不合法时 panic。
func NewWorker(db *bun.DB, nc *nats.Conn, cfg Config, opts ...WorkerOption) *Worker {
	if db == nil {
		panic("queue: nil database")
	}
	if nc == nil {
		panic("queue: nil nats connection")
	}
	if err := cfg.Validate(); err != nil {
		panic(errors.Wrap(err, "queue"))
	}
	w := &Worker{
		db:      db,
		nc:      nc,
		failed:  NewFailedJobs(db),
		cfg:     cfg,
		logger:  logging.Or(nil).With(logging.AttrComponent, "queue"),
		abandon: make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w
}

// handle 注册 topic 的处理函数，见 Topic.Handle。
func (w *Worker) handle(topic string, fn func(context.Context, []byte) error, opts []HandleOption) {
	if !validName(topic) {
		panic(fmt.Sprintf("queue: topic %q must be 1 to 64 letters, digits, '.', '_' or '-', without empty segments", topic))
	}
	h := &handler{topic: topic, fn: fn, concurrency: w.cfg.Concurrency, maxAttempts: w.cfg.MaxAttempts}
	for _, opt := range opts {
		opt(h)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		panic(fmt.Sprintf("queue: Handle(%q) after Run", topic))
	}
	for _, other := range w.handlers {
		if other.topic == topic {
			panic(fmt.Sprintf("queue: topic %q handled twice", topic))
		}
		if consumerName(other.topic) == consumerName(topic) {
			panic(fmt.Sprintf("queue: topics %q and %q differ only in '.' and '_' and cannot both be handled", other.topic, topic))
		}
	}
	w.handlers = append(w.handlers, h)
}

// Run 转发任务、处理已注册 topic 的任务，直到 ctx 被取消，然后按 Worker 的说明停止，返回 nil。
// 连不上 NATS、建不了 stream 或 consumer、队列迁移未执行时返回错误。没有注册处理函数时只转发。
// 第二次调用时返回错误。
func (w *Worker) Run(ctx context.Context) error {
	w.mu.Lock()
	handlers, started := w.handlers, w.started
	w.started = true
	w.mu.Unlock()
	if started {
		return errors.New("queue: Run called twice")
	}

	// 启动检查不随 ctx 取消：已经取消的 ctx 也照常启动再停止。
	if err := withTimeout(func(dbCtx context.Context) error {
		return checkTables(dbCtx, w.db)
	}); err != nil {
		return err
	}

	js, err := jetstream.New(w.nc, jetstream.WithPublishAsyncTimeout(publishTimeout))
	if err != nil {
		return errors.Wrap(err, "queue: jetstream")
	}
	defer func() { _ = w.nc.FlushTimeout(time.Second) }() // 发出最后的确认；连接由应用关闭
	w.js = js
	consumers := make([]jetstream.Consumer, len(handlers))
	setupCtx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	if err := ensureStream(setupCtx, js, w.cfg); err != nil {
		return err
	}
	for i, h := range handlers {
		if consumers[i], err = w.ensureConsumer(setupCtx, h); err != nil {
			return err
		}
	}

	var background, fetching sync.WaitGroup
	background.Go(func() { w.relay(ctx) })
	for i, h := range handlers {
		fetching.Go(func() { w.consume(ctx, h, consumers[i]) })
	}
	<-ctx.Done()

	w.lifecycle.Lock()
	w.stopping = true
	w.lifecycle.Unlock()
	fetching.Wait() // 不再领取新的任务
	w.drain()
	w.running.Wait()
	background.Wait()
	return nil
}

// consume 通过持久拉取（Messages）消费 c 的任务，同时处理的不超过 h.concurrency 个，直到 ctx 结束。
// 复用单条长期订阅避免集群路由抖动；consumer 被删除或拉取出错时自动重建 consumer 与拉取流。
func (w *Worker) consume(ctx context.Context, h *handler, c jetstream.Consumer) {
	slots := make(chan struct{}, h.concurrency)
	for ctx.Err() == nil {
		iter, err := c.Messages(
			jetstream.PullMaxMessages(h.concurrency),
			jetstream.PullExpiry(pullExpiry),
			jetstream.PullHeartbeat(pullHeartbeat),
		)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			w.logger.Error("start consumer messages failed", "topic", h.topic, "error", err)
			c = w.recoverConsumer(ctx, h, c)
			wait(ctx, time.Second)
			continue
		}

		stopIter := context.AfterFunc(ctx, iter.Stop)
		for {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				stopIter()
				iter.Stop()
				return
			}
			m, err := iter.Next(jetstream.NextContext(ctx))
			if err != nil {
				<-slots
				stopIter()
				iter.Stop()
				if ctx.Err() != nil {
					return
				}
				w.logger.Error("fetch jobs failed", "topic", h.topic, "error", err)
				c = w.recoverConsumer(ctx, h, c)
				wait(ctx, time.Second)
				break
			}
			w.running.Go(func() {
				defer func() { <-slots }()
				w.process(h, m)
			})
		}
	}
}

// recoverConsumer 重新确认 topic 的 consumer，用于 consumer 被误删后的自愈；失败时保留原句柄。
func (w *Worker) recoverConsumer(ctx context.Context, h *handler, fallback jetstream.Consumer) jetstream.Consumer {
	setupCtx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	again, err := w.ensureConsumer(setupCtx, h)
	if err == nil {
		return again
	}
	if ctx.Err() == nil {
		w.logger.Error("recreate consumer failed", "topic", h.topic, "error", err)
	}
	return fallback
}

// drain 等待处理中的任务写回结果，最多等待 ShutdownTimeout，超时后放回它们。
func (w *Worker) drain() {
	idle := make(chan struct{})
	go func() {
		w.inflight.Wait()
		close(idle)
	}()
	t := time.NewTimer(w.cfg.ShutdownTimeout)
	defer t.Stop()
	select {
	case <-idle:
	case <-t.C:
		close(w.abandon)
		<-idle
	}
}

// begin 登记一个开始处理的任务；停止之后返回 false，任务放回队列。
func (w *Worker) begin() bool {
	w.lifecycle.RLock()
	defer w.lifecycle.RUnlock()
	if w.stopping {
		return false
	}
	w.inflight.Add(1)
	return true
}

// process 执行一个任务并写回结果，期间按 Lease/3 延长租约。
func (w *Worker) process(h *handler, m jetstream.Msg) {
	if !w.begin() {
		_ = m.Nak() // 停止时刚收到的任务直接放回
		return
	}
	defer w.inflight.Done()

	delivered := 1 // 这条消息第几次投递：由 JetStream 原生追踪
	if md, err := m.Metadata(); err == nil {
		delivered = int(md.NumDelivered)
	}
	var env envelope
	if err := json.Unmarshal(m.Data(), &env); err != nil {
		record := failedJob{ID: uuid.Must(uuid.NewV7()), Topic: h.topic, Payload: m.Data(),
			Attempts: delivered, Error: fmt.Sprintf("%+v", errors.Wrap(err, "queue: decode message"))}
		if err := withTimeout(func(ctx context.Context) error { return w.failed.record(ctx, record) }); err != nil {
			// 写不进失败任务表时不确认：稍后重新投递，再次解码失败时再写。
			w.logger.Error("move undecodable message to failed jobs failed", "topic", h.topic, "error", err)
			_ = nakAfter(m, time.Minute)
			return
		}
		w.ackSync(context.Background(), m, h.topic)
		w.logger.Error("drop undecodable message", "topic", h.topic, "error", err)
		return
	}
	j := Job{ID: env.ID, Topic: h.topic, Payload: env.Payload, Metadata: env.Metadata, Attempt: delivered}
	if delivered == 1 {
		j.AvailableAt = env.AvailableAt
	}
	ctx, cancel := context.WithCancelCause(w.jobContext(j, h.maxAttempts))
	defer cancel(nil)
	started := time.Now()
	w.observe(ctx, Event{Kind: JobStarted, Job: j, Started: started})
	result := make(chan error, 1)
	go func() { result <- call(ctx, h.fn, j.Payload) }()

	ticker := time.NewTicker(w.cfg.Lease / 3)
	defer ticker.Stop()
	for {
		select {
		case err := <-result:
			if err == nil {
				_ = m.Ack()
				w.observe(ctx, Event{Kind: JobSucceeded, Job: j, Started: started, Duration: time.Since(started)})
				return
			}
			w.nack(ctx, h, m, j, err, started)
			return
		case <-ticker.C:
			_ = m.InProgress()
		case <-w.abandon:
			_ = m.Nak()
			w.observe(ctx, Event{Kind: JobReleased, Job: j, Started: started, Duration: time.Since(started)})
			cancel(ErrShuttingDown)
			// 等处理函数返回：Run 返回之后关闭数据库，处理函数不能还在使用它。任务已经放回，结果只记录下来。
			w.logger.DebugContext(ctx, "released job's handler returned", "topic", h.topic, "error", <-result)
			return
		}
	}
}

// nack 通过 JetStream 原生延迟重投安排重试，或者在执行 OnDead 后把任务转入失败任务表并同步确认。
func (w *Worker) nack(ctx context.Context, h *handler, m jetstream.Msg, j Job, cause error, started time.Time) {
	if !IsPermanent(cause) && j.Attempt < h.maxAttempts {
		delay := retryDelay(cause, j.Attempt)
		retryAt := time.Now().Add(delay).UTC()
		if err := nakAfter(m, delay); err != nil {
			w.logger.ErrorContext(ctx, "nak job for retry failed", "topic", j.Topic, "error", err)
		}
		w.logger.WarnContext(ctx, "job failed, will retry", "topic", j.Topic, "retry_in", delay, "error", cause)
		w.observe(ctx, Event{Kind: JobRetrying, Job: j, Started: started, Duration: time.Since(started), Err: cause, RetryAt: retryAt})
		return
	}
	if h.onDead != nil {
		if err := withTimeout(func(deadCtx context.Context) error { return callDead(deadCtx, h.onDead, j.Payload, cause) }); err != nil {
			w.logger.ErrorContext(ctx, "on dead callback failed", "topic", j.Topic, "error", err)
			_ = nakAfter(m, time.Minute)
			return
		}
	}
	record := failedJob{ID: j.ID, Topic: j.Topic, Payload: j.Payload, Metadata: j.Metadata,
		Attempts: j.Attempt, Error: fmt.Sprintf("%+v", cause)}
	if err := withTimeout(func(ctx context.Context) error { return w.failed.record(ctx, record) }); err != nil {
		// 失败任务写不进去时不确认：稍后重新投递，再次失败时再写。
		w.logger.ErrorContext(ctx, "move job to failed jobs failed", "topic", j.Topic, "error", err)
		_ = nakAfter(m, time.Minute)
		return
	}
	w.ackSync(ctx, m, j.Topic)
	w.logger.ErrorContext(ctx, "job failed", "topic", j.Topic, "error", cause)
	w.observe(ctx, Event{Kind: JobFailed, Job: j, Started: started, Duration: time.Since(started), Err: cause})
}

// ackSync 同步确认消息已处理完成，确保死信落库后消息确实从 JetStream 移除。
func (w *Worker) ackSync(ctx context.Context, m jetstream.Msg, topic string) {
	if err := withTimeout(func(ackCtx context.Context) error { return m.DoubleAck(ackCtx) }); err != nil {
		w.logger.WarnContext(ctx, "sync ack failed", "topic", topic, "error", err)
	}
}

// callDead 执行 OnDead 回调并把 panic 转为错误。
func callDead(ctx context.Context, fn func(context.Context, []byte, error) error, payload []byte, cause error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Newf("queue: on dead panic: %v\n%s", r, debug.Stack())
		}
	}()
	return fn(ctx, payload, cause)
}

// nakAfter 让 JetStream 在 d 之后重新投递 m。
func nakAfter(m jetstream.Msg, d time.Duration) error {
	if d > 0 {
		return m.NakWithDelay(d)
	}
	return m.Nak()
}

// jobContext 返回处理函数的 context：还原发布方的链路和 request_id，附上任务 ID、执行次数。
// 其中的查询都在主库执行（database.Primary）：任务在发布它的事务提交后立即送达，读库可能还没有这个事务写入的数据。
func (w *Worker) jobContext(j Job, maxAttempts int) context.Context {
	attrs := []slog.Attr{slog.String(logging.AttrMessageID, j.ID.String()), slog.Int(logging.AttrAttempt, j.Attempt)}
	for _, key := range propagated {
		if v := j.Metadata[key]; v != "" {
			attrs = append(attrs, slog.String(key, v))
		}
	}
	ctx := logging.WithAttrs(w.startSpan(context.Background(), j), attrs...)
	return context.WithValue(database.Primary(ctx), attemptKey{}, attemptInfo{j.Attempt, maxAttempts})
}

// call 调用处理函数，把 panic 转为错误。
func call(ctx context.Context, fn func(context.Context, []byte) error, payload []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Newf("queue: panic: %v\n%s", r, debug.Stack())
		}
	}()
	return fn(ctx, payload)
}

// withTimeout 以 dbTimeout 调用 fn，独立于 Run 和处理函数的 context。
func withTimeout(fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()
	return fn(ctx)
}

// wait 等待 d 或 ctx 结束。
func wait(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
