package clientgen_test

import (
	"context"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/clientgen"
	"github.com/go-tenon/tenon/v2/contract"
	"github.com/go-tenon/tenon/v2/enum"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/page"
)

type noteInput struct {
	Body struct {
		Title string `json:"title" minLength:"1" maxLength:"80"`
	}
}

// adminAPI 是带权限目录的小 API：note-create 要求 notes:write，note-list 公开。
func adminAPI(permissions []identity.Permission, required ...string) *rest.API {
	api := rest.New(chi.NewRouter(), rest.Options{Title: "Admin", BasePath: "/api/admin",
		Accounts: identity.Accounts{"staff": nil}, Permissions: permissions})
	validate := func(context.Context, string) (identity.Subject, error) {
		return identity.Subject{Type: "staff", ID: "a"}, nil
	}
	create := huma.Operation{OperationID: "note-create", Method: http.MethodPost, Path: "/notes"}
	rest.RequireToken(api, validate, required...)(&create)
	rest.Register(api, create, func(context.Context, *noteInput) (*struct{}, error) { return nil, nil })
	list := huma.Operation{OperationID: "note-list", Method: http.MethodGet, Path: "/notes"}
	rest.Public()(&list)
	rest.Register(api, list, func(context.Context, *struct{}) (*struct{}, error) { return nil, nil })
	return api
}

var catalog = []identity.Permission{
	{Name: "notes:write", Description: "写笔记"},
	{Name: "notes:admin", Description: "管理所有笔记"},
}

func TestTSMetadata(t *testing.T) {
	t.Parallel()
	app := fstest.MapFS{
		"zh-CN.yaml": {Data: []byte("validation.filled: 必须填写\nnote.missing: 没有这条笔记\n")},
		"en.yaml":    {Data: []byte("\"permission.notes:write\": Write notes\n\"permission.notes:admin\": Manage all notes\n")},
	}
	res, err := clientgen.GenerateTS(adminAPI(catalog, "notes:write"), clientgen.TSOptions{Name: "admin", Translations: []fs.FS{app}, Main: exampleMain})
	if err != nil {
		t.Fatal(err)
	}
	for file, wants := range map[string][]string{
		// 目录中的权限按名称排序，带说明与多语言标签；接口要求的权限按分组列出，公开的接口不出现。
		"permissions.ts": {
			"  \"notes:admin\": \"管理所有笔记\",\n  \"notes:write\": \"写笔记\",\n",
			"  \"en\": { \"notes:admin\": \"Manage all notes\", \"notes:write\": \"Write notes\" },\n",
			"  \"zh-CN\": { \"notes:admin\": \"管理所有笔记\", \"notes:write\": \"写笔记\" },\n",
			"  note: {\n    create: [\"notes:write\"],\n  },\n",
		},
		// 应用的翻译覆盖内置文案；只有 validation. 开头的消息。
		"messages.ts": {`"validation.filled": "必须填写"`, `"validation.min_length": "至少 {{.Min}} 个字符"`},
		// 请求体的校验规则在 components 中，说明等字段不保留。
		"schemas.ts": {`"$ref": "#/components/schemas/NoteInputBody"`, `"maxLength": 80`, `"minLength": 1`},
		"queries.ts": {`[...(options.scope?.() ?? []), "admin", ...parts]`, `queryKey: key("note", "list", ...args)`, `invalidate(context, "note")`},
	} {
		got := string(res.Files[file])
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s missing %q:\n%s", file, want, got)
			}
		}
	}
	if strings.Contains(string(res.Files["messages.ts"]), "note.missing") {
		t.Error("messages.ts includes non-validation messages")
	}
	if strings.Contains(string(res.Files["permissions.ts"]), "list:") {
		t.Error("public operation listed in required permissions")
	}

	// 没有权限目录时，只列出接口要求的权限。
	res, err = clientgen.GenerateTS(adminAPI(nil, "notes:write"), clientgen.TSOptions{Main: exampleMain})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.Files["permissions.ts"]); !strings.Contains(got, `"notes:write": "",`) || strings.Contains(got, "notes:admin") {
		t.Errorf("permissions without a catalog:\n%s", got)
	}
	// 有权限目录时，接口要求的权限必须在目录中。
	if _, err := clientgen.GenerateTS(adminAPI(catalog, "notes:delete"), clientgen.TSOptions{Main: exampleMain}); err == nil ||
		!strings.Contains(err.Error(), `note-create requires permission "notes:delete"`) {
		t.Errorf("unknown permission: %v", err)
	}
}

// 枚举的显示文字：一种语言只有部分取值有显示文字，或者所有语言都没有时警告。
func TestTSEnumWarnings(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		translations fstest.MapFS
		want         string
	}{
		"partial": {fstest.MapFS{"zh-CN.yaml": {Data: []byte("article.status.draft: 草稿\n")}}, "enum ArticleStatus has no zh-CN label for published"},
		"none":    {fstest.MapFS{}, "enum ArticleStatus has no labels"},
	} {
		res, err := clientgen.GenerateTS(exampleAPI(nil), clientgen.TSOptions{Main: exampleMain, Translations: []fs.FS{c.translations}})
		if err != nil {
			t.Fatal(err)
		}
		var enums []string
		for _, w := range res.Warnings {
			if strings.HasPrefix(w, "enum ") {
				enums = append(enums, w)
			}
		}
		if len(enums) != 1 || !strings.Contains(enums[0], c.want) {
			t.Errorf("%s: warnings %q", name, res.Warnings)
		}
	}
}

// 权限目录写入 OpenAPI 的 x-tenon-permissions，按名称排序。
func TestPermissionsInOpenAPI(t *testing.T) {
	t.Parallel()
	data, err := adminAPI(catalog, "notes:write").OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	want := `"x-tenon-permissions":[{"name":"notes:admin","description":"管理所有笔记"},{"name":"notes:write","description":"写笔记"}]`
	if !strings.Contains(string(data), want) {
		t.Errorf("openapi.json missing %s:\n%s", want, data)
	}
}

type noteDTO struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type noteListOut struct{ Body page.Offset[noteDTO] }

// 资源：接口要求的权限写进 permissions；缺少显示文字时返回警告。
func TestTSResource(t *testing.T) {
	t.Parallel()
	api := rest.New(chi.NewRouter(), rest.Options{Title: "Admin", Accounts: identity.Accounts{"staff": nil}, Permissions: catalog})
	validate := func(context.Context, string) (identity.Subject, error) {
		return identity.Subject{Type: "staff", ID: "a"}, nil
	}
	list := huma.Operation{OperationID: "note-list", Method: http.MethodGet, Path: "/notes"}
	rest.RequireToken(api, validate, "notes:admin")(&list)
	rest.Register(api, list, func(context.Context, *struct{}) (*noteListOut, error) { return nil, nil })
	create := huma.Operation{OperationID: "note-create", Method: http.MethodPost, Path: "/notes"}
	rest.RequireToken(api, validate, "notes:write")(&create)
	rest.Register(api, create, func(context.Context, *noteInput) (*struct{}, error) { return nil, nil })
	api.Resource(rest.Resource{Name: "note", List: "note-list", Create: "note-create"})

	res, err := clientgen.GenerateTS(api, clientgen.TSOptions{Main: exampleMain, Translations: []fs.FS{fstest.MapFS{
		"zh-CN.yaml": {Data: []byte("note.title: 笔记\nnote.fields.title: 标题\n")},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	src := string(res.Files["resources.ts"])
	for _, want := range []string{
		`list: ["note", "list"]`,
		`list: ["notes:admin"]`,
		`create: ["notes:write"]`,
		`{ name: "id", type: "string", required: true }`,
		`{ name: "title", type: "string", required: true }`,
		`fields: { title: "标题" }`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("resources.ts missing %s:\n%s", want, src)
		}
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "resource note has no zh-CN label for note.fields.id") {
		t.Errorf("warnings %q", res.Warnings)
	}
}

type siteSettings struct {
	Name       string `json:"name" minLength:"1"`
	SignupOpen bool   `json:"signup_open"`
}

type siteSettingsOut struct{ Body siteSettings }
type siteSettingsIn struct{ Body siteSettings }

// 设置：两个接口的位置和要求的权限、表单字段、显示文字；缺少显示文字时返回警告。
func TestTSSettings(t *testing.T) {
	t.Parallel()
	api := rest.New(chi.NewRouter(), rest.Options{Title: "Admin", Accounts: identity.Accounts{"staff": nil}, Permissions: catalog})
	validate := func(context.Context, string) (identity.Subject, error) {
		return identity.Subject{Type: "staff", ID: "a"}, nil
	}
	get := huma.Operation{OperationID: "site-settings-get", Method: http.MethodGet, Path: "/settings/site"}
	rest.RequireToken(api, validate, "notes:admin")(&get)
	rest.Register(api, get, func(context.Context, *struct{}) (*siteSettingsOut, error) { return nil, nil })
	update := huma.Operation{OperationID: "site-settings-update", Method: http.MethodPut, Path: "/settings/site"}
	rest.RequireToken(api, validate, "notes:write")(&update)
	rest.Register(api, update, func(context.Context, *siteSettingsIn) (*siteSettingsOut, error) { return nil, nil })
	api.Settings(rest.Settings{Name: "site", Get: "site-settings-get", Update: "site-settings-update"})

	res, err := clientgen.GenerateTS(api, clientgen.TSOptions{Main: exampleMain, Translations: []fs.FS{fstest.MapFS{
		"zh-CN.yaml": {Data: []byte("site.title: 站点设置\nsite.fields.name: 站点名称\n")},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	src := string(res.Files["settings.ts"])
	for _, want := range []string{
		`operations: { get: ["site", "settingsGet"], update: ["site", "settingsUpdate"] }`,
		`permissions: { get: ["notes:admin"], update: ["notes:write"] }`,
		`{ name: "name", type: "string", required: true }`,
		`{ name: "signup_open", type: "boolean", required: true }`,
		`title: "站点设置"`,
		`fields: { name: "站点名称" }`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("settings.ts missing %s:\n%s", want, src)
		}
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "settings site has no zh-CN label for site.fields.signup_open") {
		t.Errorf("warnings %q", res.Warnings)
	}
}

type roleDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type roleListOut struct{ Body page.Offset[roleDTO] }

type memberListIn struct {
	page.OffsetParams
	RoleID string `query:"role_id"`
}

type memberDTO struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	RoleID   string `json:"role_id"`
	RoleName string `json:"role_name"`
}

type memberListOut struct{ Body page.Offset[memberDTO] }

type memberCreateIn struct {
	Body struct {
		Name    string   `json:"name" minLength:"1"`
		RoleID  string   `json:"role_id"`
		RoleIDs []string `json:"role_ids,omitempty"`
	}
}

type defaultRoleSettings struct {
	DefaultRoleID string `json:"default_role_id"`
}

type defaultRoleSettingsOut struct{ Body defaultRoleSettings }
type defaultRoleSettingsIn struct{ Body defaultRoleSettings }

// 引用字段：生成的 resources.ts 和 settings.ts 中带上 ref，columns 不带 ref；目标资源不存在时报错。
func TestTSResourceRefs(t *testing.T) {
	t.Parallel()
	build := func(target string) *rest.API {
		api := rest.New(chi.NewRouter(), rest.Options{Title: "Admin"})
		reg := func(id, method, path string) huma.Operation {
			op := huma.Operation{OperationID: id, Method: method, Path: path}
			rest.Public()(&op)
			return op
		}
		rest.Register(api, reg("member-list", http.MethodGet, "/members"), func(context.Context, *memberListIn) (*memberListOut, error) { return nil, nil })
		rest.Register(api, reg("member-create", http.MethodPost, "/members"), func(context.Context, *memberCreateIn) (*struct{}, error) { return nil, nil })
		rest.Register(api, reg("role-list", http.MethodGet, "/roles"), func(context.Context, *struct{}) (*roleListOut, error) { return nil, nil })
		rest.Register(api, reg("workspace-settings-get", http.MethodGet, "/settings/workspace"), func(context.Context, *struct{}) (*defaultRoleSettingsOut, error) { return nil, nil })
		rest.Register(api, reg("workspace-settings-update", http.MethodPut, "/settings/workspace"), func(context.Context, *defaultRoleSettingsIn) (*defaultRoleSettingsOut, error) { return nil, nil })
		// member 先于 role 声明，验证声明顺序不影响引用解析。
		api.Resource(rest.Resource{
			Name:    "member",
			List:    "member-list",
			Create:  "member-create",
			Columns: []string{"name", "role_id", "role_name"},
			Filters: []string{"role_id"},
			Refs:    map[string]string{"role_id": target, "role_ids": target},
		})
		api.Resource(rest.Resource{Name: "role", List: "role-list"})
		api.Settings(rest.Settings{
			Name:   "workspace",
			Get:    "workspace-settings-get",
			Update: "workspace-settings-update",
			Refs:   map[string]string{"default_role_id": target},
		})
		return api
	}

	res, err := clientgen.GenerateTS(build("role"), clientgen.TSOptions{Main: exampleMain})
	if err != nil {
		t.Fatal(err)
	}
	resSrc := string(res.Files["resources.ts"])
	for _, want := range []string{
		`{ name: "role_id", type: "string", required: true }`,
		`{ name: "role_id", type: "string", ref: "role" }`,
		`{ name: "role_id", type: "string", ref: "role", required: true }`,
		`{ name: "role_ids", type: "array", items: "string", ref: "role" }`,
	} {
		if !strings.Contains(resSrc, want) {
			t.Errorf("resources.ts missing %s:\n%s", want, resSrc)
		}
	}
	setSrc := string(res.Files["settings.ts"])
	if want := `{ name: "default_role_id", type: "string", ref: "role", required: true }`; !strings.Contains(setSrc, want) {
		t.Errorf("settings.ts missing %s:\n%s", want, setSrc)
	}

	// 目标资源未声明时返回错误。
	if _, err := clientgen.GenerateTS(build("missing-role"), clientgen.TSOptions{Main: exampleMain}); err == nil ||
		!strings.Contains(err.Error(), `targets unknown resource "missing-role"`) {
		t.Fatalf("unknown target resource: err=%v", err)
	}
}

type inlineStatus string

const (
	inlineDraft     inlineStatus = "draft"
	inlinePublished inlineStatus = "published"
)

var inlineStatuses = enum.New("inline.status", enum.Item(inlineDraft, "草稿"), enum.Item(inlinePublished, "已发布"))

func (inlineStatus) Schema(r huma.Registry) *huma.Schema {
	return contract.EnumSchema(r, inlineStatuses)
}

type inlineItem struct {
	ID     string       `json:"id"`
	Title  string       `json:"title"`
	Status inlineStatus `json:"status"`
}

type inlineListOut struct{ Body page.Offset[inlineItem] }

type inlineSettings struct {
	SiteName string `json:"site_name"`
}

type inlineSettingsOut struct{ Body inlineSettings }
type inlineSettingsIn struct{ Body inlineSettings }

// 内联默认显示文字：无需翻译文件即可为源语言生成完整的枚举、资源和设置标签，不报警告；翻译文件中的同名键覆盖它。
func TestTSInlineLabels(t *testing.T) {
	t.Parallel()
	api := rest.New(chi.NewRouter(), rest.Options{Title: "Inline"})
	reg := func(id, method, path string) huma.Operation {
		op := huma.Operation{OperationID: id, Method: method, Path: path}
		rest.Public()(&op)
		return op
	}
	rest.Register(api, reg("post-list", http.MethodGet, "/posts"), func(context.Context, *struct{}) (*inlineListOut, error) { return nil, nil })
	rest.Register(api, reg("post-publish", http.MethodPost, "/posts/{id}/publish"), func(context.Context, *struct {
		ID string `path:"id"`
	}) (*struct{}, error) {
		return nil, nil
	})
	rest.Register(api, reg("site-get", http.MethodGet, "/settings/site"), func(context.Context, *struct{}) (*inlineSettingsOut, error) { return nil, nil })
	rest.Register(api, reg("site-update", http.MethodPut, "/settings/site"), func(context.Context, *inlineSettingsIn) (*inlineSettingsOut, error) { return nil, nil })

	api.Resource(rest.Resource{
		Name:         "post",
		Title:        "文章",
		List:         "post-list",
		Labels:       map[string]string{"id": "编号", "title": "标题", "status": "状态"},
		Descriptions: map[string]string{"title": "展示在列表页"},
		Actions:      []rest.Action{{Name: "publish", Label: "发布", Operation: "post-publish"}},
	})
	api.Settings(rest.Settings{
		Name:         "site",
		Title:        "站点设置",
		Get:          "site-get",
		Update:       "site-update",
		Labels:       map[string]string{"site_name": "站点名称"},
		Descriptions: map[string]string{"site_name": "显示在浏览器标题栏"},
	})

	// 零翻译文件：仅凭 Go 中的默认显示文字就能生成完整的 zh-CN 标签，且无警告。
	res, err := clientgen.GenerateTS(api, clientgen.TSOptions{Main: exampleMain})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) > 0 {
		t.Fatalf("unexpected warnings with inline labels: %q", res.Warnings)
	}
	for file, wants := range map[string][]string{
		"enums.ts":     {`"zh-CN": { draft: "草稿", published: "已发布" }`},
		"resources.ts": {`title: "文章"`, `fields: { id: "编号", title: "标题", status: "状态" }`, `descriptions: { title: "展示在列表页" }`, `actions: { publish: "发布" }`},
		"settings.ts":  {`title: "站点设置"`, `fields: { site_name: "站点名称" }`, `descriptions: { site_name: "显示在浏览器标题栏" }`},
	} {
		src := string(res.Files[file])
		for _, want := range wants {
			if !strings.Contains(src, want) {
				t.Errorf("%s missing %s:\n%s", file, want, src)
			}
		}
	}

	// 多语言：en.yaml 补充英文译文，zh-CN.yaml 覆盖单个词条，其余仍取内联默认文字。
	multi, err := clientgen.GenerateTS(api, clientgen.TSOptions{
		Main: exampleMain,
		Translations: []fs.FS{fstest.MapFS{
			"zh-CN.yaml": {Data: []byte("inline.status.draft: 草稿箱\n")},
			"en.yaml": {Data: []byte(
				"inline.status.draft: Draft\ninline.status.published: Published\n" +
					"post.title: Posts\npost.fields.id: ID\npost.fields.title: Title\npost.fields.status: Status\npost.actions.publish: Publish\n" +
					"site.title: Site Settings\nsite.fields.site_name: Site Name\n",
			)},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(multi.Warnings) > 0 {
		t.Fatalf("unexpected multi warnings: %q", multi.Warnings)
	}
	if src := string(multi.Files["enums.ts"]); !strings.Contains(src, `"zh-CN": { draft: "草稿箱", published: "已发布" }`) || !strings.Contains(src, `"en": { draft: "Draft", published: "Published" }`) {
		t.Errorf("multi enums.ts:\n%s", src)
	}
	if src := string(multi.Files["resources.ts"]); !strings.Contains(src, `title: "Posts"`) || !strings.Contains(src, `title: "文章"`) {
		t.Errorf("multi resources.ts:\n%s", src)
	}
}
