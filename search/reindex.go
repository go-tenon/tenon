package search

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/internal/indexversion"
	"github.com/go-tenon/tenon/v2/operation"
)

// errSuperseded 表示重建已被之后发起的重建取代，操作变为 failed，Error 是 search.reindex_superseded。
var errSuperseded = errorx.Define(errorx.Conflict, "search.reindex_superseded")

// ReindexBatch 是重建时 ScanFunc 一次返回的 key 数，每处理完一批保存一次进度。
const ReindexBatch = indexversion.ReindexBatch

// ScanFunc 按应用自己的稳定顺序（例如主键）返回 after 之后的最多 limit 个 key；after 为空时从头开始，
// 返回空时结束。重建用它列出所有可能有文档的 key，每个 key 再用 LoadFunc 读取，读不到文档的 key 直接跳过。
type ScanFunc func(ctx context.Context, db bun.IDB, after string, limit int) ([]string, error)

// Reindex 登记 owner 发起的重建，在 tx 中发布重建任务，返回 pending 状态的操作，操作的类型是 search.reindex.<name>。
// 修改了文档类型的字段或者分词器之后用它重建索引，也可以用来修复绕过 Sync 修改数据造成的不一致。
//
// 重建写入索引的一个新版本，查询在完成之前仍然使用原来的版本：
//
//   - 事务提交后，同步同时写入原来的版本和新版本，重建期间的修改两边都有；
//   - 重建任务用 ScanFunc 列出所有的 key，逐个读取并写入新版本，进度记在操作中，任务重试时从上次保存的地方继续；
//   - 全部写入后新版本成为查询使用的版本，原来的版本随后删除。
//
// 重建期间查询使用原来的数据：新加的过滤字段在其中没有值，换了分词器时原来的数据按新的方式查询，可能搜不全。
// 正在进行的重建被新的重建取代，它的操作变为 failed，Error 是 search.reindex_superseded。
// 文档无法建索引的 key 计为失败的单位，其他 key 照常处理。
func (ix *Index[D]) Reindex(ctx context.Context, tx bun.IDB, ops *operation.Service, owner identity.Subject) (*operation.Operation, error) {
	return indexes.Reindex(ctx, tx, ops, owner, "search", ix.name, ix.reindex)
}

// rebuild 执行操作 id 的重建。
func (ix *Index[D]) rebuild(ctx context.Context, db *bun.DB, ops *operation.Service, load LoadFunc[D], scan ScanFunc, id uuid.UUID) error {
	return indexes.Rebuild(ctx, db, ops, ix.name, id, indexversion.RebuildConfig{
		Prefix:    "search",
		Invalid:   errInvalid,
		DropStale: func(ctx context.Context) error { return dropStale(ctx, db, ix.name) },
		CheckKey:  checkKey,
		Scan: func(ctx context.Context, after string, limit int) ([]string, error) {
			return scan(ctx, db, after, limit)
		},
		Refresh: func(ctx context.Context, key string, version int) error {
			return ix.refresh(ctx, db, load, key, version)
		},
	})
}
