package vector

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/qdrant/go-client/qdrant"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/operation"
	"github.com/go-tenon/tenon/v2/queue"
	"github.com/go-tenon/tenon/v2/search"
)

// validName 是索引名称的格式，它也是 collection 名称和同步任务 topic 的一部分。
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// 这个包使用的 payload 字段，以 _ 开头，不与过滤字段冲突。
const (
	payloadKey    = "_key"    // 文档所属的 key
	payloadPos    = "_pos"    // 文档在 key 的文档中的位置，从 0 开始
	payloadHash   = "_hash"   // 计算向量的内容的 SHA-256（见 Content.fingerprint），内容不变时沿用原来的向量
	payloadTenant = "_tenant" // 文档所在的租户
	payloadDoc    = "_doc"    // 编码为 JSON 的文档
)

// batchSize 是一次写入 Qdrant 的最多文档数。
const batchSize = 256

// errInvalid 标记无法建索引的文档，例如计算向量的内容为空、引用的文件不存在、模型不接受图片。
// 重试也是徒劳，同步任务直接转入失败任务表。
var errInvalid = errors.New("vector: invalid document")

// pointSpace 是 point ID 的 UUID 命名空间：同一个 key 的同一个位置总是同一个 ID，重复写入覆盖原来的。
var pointSpace = uuid.MustParse("1b2f1a6e-3f3c-4f57-9b1e-6c4f0d3e8a21")

// Index 是一个向量索引，D 是它的文档类型。用 Define 声明为包级变量，同步和查询都通过它。
type Index[D any] struct {
	name    string
	schema  *schema
	sync    queue.Topic[string]
	reindex queue.Topic[uuid.UUID]
}

// Define 声明名为 name 的索引。文档类型 D 的字段用 vector 标签说明用途：
//
//   - embed：计算向量的内容，有且只有一个。它是 string，或者是 Content（文字、图片，或二者放在一起，
//     见 FilePart）。只用来计算向量的内容可以是 json:"-"，例如 split.Chunk.TextWithContext() 的结果。
//   - filter：过滤用的值，可以是字符串、布尔、整数、浮点数、time.Time、
//     实现 encoding.TextMarshaler 的类型（例如 uuid.UUID），以及它们的切片（多个值）和指针（nil 为没有值）。
//     开头的 _ 以及名称中的 .、[、] 留给框架和查询语法，字段的 JSON 名称避开它们。
//   - tenant：文档所在的租户，string。有它时查询总是限定在 Query.Tenant 中。
//
// 例如：
//
//	type ChunkDoc struct {
//	    FileID  uuid.UUID `json:"file_id" vector:"filter"`
//	    Tenant  string    `json:"tenant" vector:"tenant"`
//	    Text    string    `json:"text"`
//	    Pages   []int     `json:"pages" vector:"filter"`
//	    Context string    `json:"-" vector:"embed"`
//	}
//
//	var Chunks = vector.Define[ChunkDoc]("attachment-chunks")
//
// 过滤条件按字段的 JSON 名称引用字段。文档整体编码为 JSON 保存在索引中，查询结果直接解码出 D，
// 所以 D 只放使用查询结果需要的字段。
//
// 一个 key 可以有多个文档，例如商品的标题一个文档、每张图片一个文档；Query.GroupByKey 让每个 key 只返回最接近的一个。
//
// 默认只按模型计算的向量检索语义，用 Hybrid 声明为混合索引后同时按关键词检索。
//
// name 由小写字母、数字、_、.、- 组成，最长 63 字节。D 的标签不正确时 panic。
func Define[D any](name string, opts ...IndexOption) *Index[D] {
	if !validName.MatchString(name) {
		panic(errors.Newf("vector: invalid index name %q", name))
	}
	s, err := parseSchema(reflect.TypeFor[D]())
	if err != nil {
		panic(err)
	}
	for _, opt := range opts {
		opt(s)
	}
	return &Index[D]{
		name: name, schema: s,
		sync:    queue.Topic[string]("vector.sync." + name),
		reindex: queue.Topic[uuid.UUID]("vector.reindex." + name),
	}
}

// IndexOption 是 Define 的选项。
type IndexOption func(*schema)

// Hybrid 把索引声明为混合索引：除了模型计算的向量，还用 tok 切分 embed 字段的文字，按 BM25 计算关键词的稀疏向量。
// 只有图片、没有文字的文档只参与语义检索。
// 查询时语义和关键词两路分别检索，再按排名用 RRF 融合，型号、编号、人名这类语义相近却不对的结果因此排在后面。
// tok 通常是 search.Bigram，需要按词语切分时用 search/gse。
//
// 混合索引的 collection 与普通索引的结构不同：给已有的索引加上或去掉 Hybrid、换分词器之后都要用 Reindex 重建，
// 重建完成之前原来的版本按原来的方式写入和查询。
func Hybrid(tok search.Tokenizer) IndexOption {
	if tok == nil {
		panic("vector: nil tokenizer")
	}
	return func(s *schema) { s.tokenizer = tok }
}

// Name 返回索引的名称。
func (ix *Index[D]) Name() string { return ix.name }

// SyncTopic 返回索引文档同步的队列主题，可供 queueapi.Options.Topics 声明显示名称和说明。
func (ix *Index[D]) SyncTopic() queue.Topic[string] { return ix.sync }

// ReindexTopic 返回索引重建的队列主题，可供 queueapi.Options.Topics 声明显示名称和说明。
func (ix *Index[D]) ReindexTopic() queue.Topic[uuid.UUID] { return ix.reindex }

// LoadFunc 返回 key 当前要被检索的文档，没有时（已删除、未发布）返回空，索引中这个 key 原有的文档随之删除。
// 一个 key 可以对应多个文档，例如一个附件切分出的多个分段。
//
// 它在同步事务中执行，tx 是这个事务：用 tx 读取数据，读到的就是最新的状态。
// 同一个 key 的同步依次执行，因此它只应读取数据，耗时的处理（转换、切分文件）放在之前的任务中完成。
type LoadFunc[D any] func(ctx context.Context, tx bun.IDB, key string) ([]D, error)

// Sync 发布 keys 的同步任务。db 通常是修改数据的事务：事务提交后才同步，回滚时一起取消。
//
// 任务只带 key，处理时用 LoadFunc 重新读取当前的数据，所以重复、乱序执行的结果都一样。key 必填。
func (ix *Index[D]) Sync(ctx context.Context, db bun.IDB, keys ...string) error {
	for _, key := range keys {
		if err := checkKey(key); err != nil {
			return err
		}
	}
	return errors.Wrapf(ix.sync.PublishAll(ctx, db, keys), "vector: publish %s sync", ix.name)
}

// Handle 把同步任务和重建任务（见 Reindex）的处理函数注册到 w，
// load 读取一个 key 的文档，scan 在重建时列出所有的 key。opts 调整同步任务的处理。
// 文档无法建索引（例如计算向量的文本为空）时同步任务直接转入失败任务表。
func (ix *Index[D]) Handle(w *queue.Worker, s *Store, load LoadFunc[D], scan ScanFunc, opts ...queue.HandleOption) {
	if s == nil || load == nil || scan == nil {
		panic("vector: nil store, load or scan function")
	}
	ix.sync.Handle(w, func(ctx context.Context, key string) error {
		err := ix.Refresh(ctx, s, load, key)
		if errors.Is(err, errInvalid) {
			return queue.Permanent(err)
		}
		return err
	}, opts...)
	ops := operation.New(s.db)
	ix.reindex.Handle(w, func(ctx context.Context, id uuid.UUID) error {
		return ix.rebuild(ctx, s, ops, load, scan, id)
	})
}

// Refresh 立即同步 keys，与同步任务的处理相同。用于测试，或者需要马上能查到的场合。
// 重建期间同时写入查询使用的版本和正在重建的版本。
//
// 每个 key 在短事务中登记版本号并读取文档，向量计算与 Qdrant 写入在事务外执行，
// 写完后校验版本号未变，避免长事务占满数据库连接池，同时确保并发更新收敛到最新数据。
func (ix *Index[D]) Refresh(ctx context.Context, s *Store, load LoadFunc[D], keys ...string) error {
	for _, key := range keys {
		if err := checkKey(key); err != nil {
			return err
		}
	}
	for _, key := range keys {
		if err := ix.refresh(ctx, s, load, key, 0); err != nil {
			return err
		}
	}
	return nil
}

// checkKey 检查文档的键不为空。
func checkKey(key string) error {
	if key == "" {
		return errors.New("vector: empty key")
	}
	return nil
}

// lockKey 在进程内按 index 和 key 串行化同步，减少重复读取与模型调用。
func (s *Store) lockKey(index, key string) func() {
	k := index + "\x00" + key
	s.mu.Lock()
	e, ok := s.locks[k]
	if !ok {
		e = &keyLock{}
		s.locks[k] = e
	}
	e.refs++
	s.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		s.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(s.locks, k)
		}
		s.mu.Unlock()
	}
}

// refresh 同步 key：短事务中写入单调递增的 synced_at 并读取文档，在事务外执行模型计算和 Qdrant 写入，
// 完成后核对 synced_at 未被更新的并发同步推进；若发生并发更新则自动重读最新快照收敛。
func (ix *Index[D]) refresh(ctx context.Context, s *Store, load LoadFunc[D], key string, build int) error {
	unlock := s.lockKey(ix.name, key)
	defer unlock()

	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var (
			stamp    time.Time
			versions []int
			entries  []entry
		)
		err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			// 短事务登记本次同步的单调时间戳并读取一致的文档快照，外部 I/O 放在事务提交后执行。
			err := tx.NewRaw(`INSERT INTO vector_keys (index_name, doc_key, synced_at) VALUES (?, ?, ?) `+
				`ON CONFLICT (index_name, doc_key) DO UPDATE SET synced_at = GREATEST(vector_keys.synced_at + interval '1 microsecond', excluded.synced_at) `+
				`RETURNING synced_at`,
				ix.name, key, time.Now().UTC()).Scan(ctx, &stamp)
			if err != nil {
				return errors.Wrap(err, "vector: stamp key")
			}
			versions = []int{build}
			if build == 0 {
				if versions, err = indexes.Versions(ctx, tx, ix.name); err != nil {
					return err
				}
			}
			docs, err := load(ctx, tx, key)
			if err != nil {
				return err
			}
			entries, err = ix.entries(key, docs)
			return err
		})
		if err != nil {
			return errors.Wrapf(err, "vector: sync %s %q", ix.name, key)
		}

		for _, v := range versions {
			if err := ix.write(ctx, s, v, key, entries); err != nil {
				return errors.Wrapf(err, "vector: sync %s %q", ix.name, key)
			}
		}

		if len(entries) == 0 {
			res, err := s.db.NewRaw(`DELETE FROM vector_keys WHERE index_name = ? AND doc_key = ? AND synced_at = ?`,
				ix.name, key, stamp).Exec(ctx)
			if err != nil {
				return errors.Wrapf(err, "vector: sync %s %q", ix.name, key)
			}
			if n, err := res.RowsAffected(); err == nil && n > 0 {
				return nil
			}
			// 并发写入推进了 synced_at 或记录已不存在：核对是否仍有更新需要收敛。
		}
		var current time.Time
		err = s.db.NewRaw(`SELECT synced_at FROM vector_keys WHERE index_name = ? AND doc_key = ?`, ix.name, key).Scan(ctx, &current)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return errors.Wrapf(err, "vector: sync %s %q", ix.name, key)
		}
		if current.Equal(stamp) {
			return nil
		}
	}
	return errors.Wrapf(errors.New("vector: concurrent sync did not converge"), "vector: sync %s %q", ix.name, key)
}

// write 把 key 在版本 version 中原有的文档替换为 entries，用建立这个版本的模型计算向量。
func (ix *Index[D]) write(ctx context.Context, s *Store, version int, key string, entries []entry) error {
	collection := s.collection(ix.name, version)
	// 重建可能在读取版本之后切换并删除了 version：这时会重新创建它，写入的文档只在这个孤立的版本中，
	// 下一次重建开始时随其他废弃的版本一起删除
	c, _, err := s.open(ctx, collection, ix.schema, true)
	if err != nil {
		return err
	}
	points, err := s.embed(ctx, collection, c, key, entries)
	if err != nil {
		return err
	}
	for start := 0; start < len(points); start += batchSize {
		_, err := s.client.Upsert(ctx, &qdrant.UpsertPoints{
			CollectionName: collection, Points: points[start:min(start+batchSize, len(points))], Wait: qdrant.PtrOf(true),
		})
		if err != nil {
			return errors.Wrap(err, "vector: upsert points")
		}
	}
	// 删除这个 key 原来比现在多出的文档
	_, err = s.client.Delete(ctx, &qdrant.DeletePoints{
		CollectionName: collection, Wait: qdrant.PtrOf(true),
		Points: qdrant.NewPointsSelectorFilter(&qdrant.Filter{Must: []*qdrant.Condition{
			qdrant.NewMatchKeyword(payloadKey, key),
			qdrant.NewRange(payloadPos, &qdrant.Range{Gte: qdrant.PtrOf(float64(len(points)))}),
		}}),
	})
	return errors.Wrap(err, "vector: delete points")
}

// entry 是一个文档要写入 Qdrant 的内容。
type entry struct {
	content Content // 计算向量的内容
	hash    string  // content 的指纹
	sparse  sparse  // 混合索引中 content 的文字的稀疏向量
	point   *qdrant.PointStruct
}

// entries 把 key 的文档转换为 point，向量留空，由 Store.embed 填入。
func (ix *Index[D]) entries(key string, docs []D) ([]entry, error) {
	out := make([]entry, len(docs))
	for i, d := range docs {
		v := reflect.ValueOf(d)
		content := ix.schema.content(v)
		if err := content.validate(); err != nil {
			return nil, errors.Mark(errors.Wrapf(err, "vector: document %d has nothing to embed", i), errInvalid)
		}
		b, err := json.Marshal(d)
		if err != nil {
			return nil, errors.Mark(errors.Wrap(err, "vector: encode document"), errInvalid)
		}
		hash := content.fingerprint()
		payload := map[string]*qdrant.Value{
			payloadKey:  qdrant.NewValueString(key),
			payloadPos:  qdrant.NewValueInt(int64(i)),
			payloadHash: qdrant.NewValueString(hash),
			payloadDoc:  qdrant.NewValueString(string(b)),
		}
		if f := ix.schema.tenant; f != nil {
			var tenant string
			if t, ok := f.get(v); ok {
				tenant = t.String()
			}
			payload[payloadTenant] = qdrant.NewValueString(tenant)
		}
		for name, f := range ix.schema.filters {
			value, err := f.payload(v)
			if err != nil {
				return nil, errors.Mark(err, errInvalid)
			}
			if value != nil {
				payload[name] = value
			}
		}
		out[i] = entry{content: content, hash: hash, point: &qdrant.PointStruct{Id: pointID(key, i), Payload: payload}}
		if tok := ix.schema.tokenizer; tok != nil {
			out[i].sparse = documentSparse(tok, content.text())
		}
	}
	return out, nil
}

// pointID 返回文档 key 的第 pos 块在 Qdrant 中的 ID，由键和位置确定。
func pointID(key string, pos int) *qdrant.PointId {
	return qdrant.NewIDUUID(uuid.NewSHA1(pointSpace, []byte(key+"\x00"+strconv.Itoa(pos))).String())
}
