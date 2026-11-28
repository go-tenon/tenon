package migratecmd

import (
	"fmt"
	"io/fs"

	"github.com/spf13/cobra"

	"github.com/go-tenon/tenon/v2/command"
	"github.com/go-tenon/tenon/v2/database/migrate"
)

// Publish 创建按需注册的 publish 子命令，把 sources 中的迁移原样复制到 --dir，例如
// Publish(login.Migrations(), apitoken.Migrations())。通过 New(...).AddCommand(Publish(...)) 挂载；只复制文件。
func Publish(sources ...fs.FS) *cobra.Command {
	var dir string
	cmd := command.Leaf("publish", "把框架迁移发布到应用目录", func(cmd *cobra.Command) error {
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		written, err := migrate.Publish(dir, sources...)
		for _, name := range written {
			if _, writeErr := fmt.Fprintln(cmd.OutOrStdout(), name); writeErr != nil {
				return writeErr
			}
		}
		return err
	})
	cmd.Flags().StringVar(&dir, "dir", "migrations", "应用的 SQL 迁移目录")
	return cmd
}
