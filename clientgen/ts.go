package clientgen

import (
	_ "embed"
	"encoding/json"
	"go/token"
	"io/fs"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/cockroachdb/errors"
	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/tools/go/packages"

	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/i18n"
)

//go:embed ts/runtime.ts
var tsRuntime string

// TSOptions 配置 TypeScript 客户端的生成。
type TSOptions struct {
	Name            string            // 这个 API 的客户端名称（目录名），写在 query key 中；空表示 api。
	DefaultLanguage string            // 源语言标签，例如 zh-CN（为空时默认 zh-CN）；Go 中内联的默认显示文字归入这一语言。
	Translations    []fs.FS           // 应用的翻译文件，与 i18n.New 的 sources 相同；messages.ts 中它们覆盖框架内置的验证提示。
	Main            string            // Main 与 Options.Main 相同：在主包依赖的、属于应用模块和 Tenon 的包中查找 errorx.Define 定义的错误码。
	Dir             string            // 加载源码的工作目录，空表示当前目录。
	Rename          map[string]string // 把服务端包的导入路径映射为错误码分组的名字，用于两个包同名的情况。
}

// GenerateTS 从 api 登记的端点生成独立的 TypeScript 客户端：
//
//   - api.ts：OpenAPI 中的类型，以及 createClient。接口按 operationId 分组，article-publish 生成
//     client.article.publish；路径参数按顺序作为参数，查询参数、请求头和请求体合成最后一个参数；
//   - errors.ts：errorx.Define 定义的错误码，按包分组，例如 ArticleErrors.SlugTaken；
//   - runtime.ts：发送请求、处理会话过期与二次确认、ApiError、事件流和下载；
//   - schemas.ts：每个接口的请求体和查询参数的校验规则（JSON Schema 的子集）；
//   - messages.ts：各语言的验证提示模板，框架内置的文案加上 Translations 中的覆盖；
//   - permissions.ts：权限目录（rest.Options.Permissions）和每个接口要求的权限；
//   - queries.ts：TanStack Query 的查询和修改选项；
//   - enums.ts：contract.EnumSchema 登记的枚举的取值和各语言的显示文字；
//   - resources.ts：rest.API.Resource 声明的资源；
//   - settings.ts：rest.API.Settings 声明的设置页面；
//   - kit.ts：createKit，把客户端和上面的元数据合成一个对象，交给 @go-tenon/ui 的资源和设置模型。
//
// 类型来自 Huma 生成的 OpenAPI 文档，与 openapi.json 一致。
func GenerateTS(api *rest.API, opts TSOptions) (*Result, error) {
	codes, templates, err := loadTSInputs([]*rest.API{api}, opts)
	if err != nil {
		return nil, err
	}
	return generateTSWith(api, opts, codes, templates)
}

// loadTSInputs 为一组 API 统一加载主包错误码与翻译模板，避免多个 API 重复解析源码与语言文件。
func loadTSInputs(apis []*rest.API, opts TSOptions) ([]codeGroup, map[string]map[string]string, error) {
	g := &generator{
		opts:    Options{Main: opts.Main, Dir: opts.Dir, Rename: opts.Rename},
		fset:    token.NewFileSet(),
		pkgs:    map[string]*packages.Package{},
		modules: map[string]bool{frameworkModule: true},
		docs:    map[string]map[token.Pos]string{},
	}
	if err := g.load(apis...); err != nil {
		return nil, nil, err
	}
	templates, err := i18n.Templates(opts.Translations...)
	if err != nil {
		return nil, nil, errors.Wrap(err, "clientgen: translations")
	}
	return g.collectCodes(), templates, nil
}

// generateTSWith 使用预加载的错误码和翻译模板为单个 API 生成 TypeScript 客户端。
func generateTSWith(api *rest.API, opts TSOptions, codes []codeGroup, templates map[string]map[string]string) (*Result, error) {
	t := &tsGen{api: api, registry: api.OpenAPI().Components.Schemas}
	res := &Result{Files: map[string][]byte{}}
	errorsTS, err := t.errors(codes, opts.Rename)
	if err != nil {
		return nil, err
	}
	apiTS, err := t.client(res)
	if err != nil {
		return nil, err
	}
	schemasTS, err := t.schemasTS()
	if err != nil {
		return nil, err
	}
	defaultLang := opts.DefaultLanguage
	if defaultLang == "" {
		defaultLang = i18n.LocaleZhCN
	}
	permissionsTS, err := t.permissionsTS(templates, defaultLang)
	if err != nil {
		return nil, err
	}
	name := opts.Name
	if name == "" {
		name = "api"
	}
	queriesTS, err := t.queriesTS(name)
	if err != nil {
		return nil, err
	}
	enumsTS, warnings := t.enumsTS(templates, defaultLang)
	res.Warnings = append(res.Warnings, warnings...)
	resourcesTS, warnings, err := t.resourcesTS(templates, defaultLang)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, warnings...)
	settingsTS, warnings, err := t.settingsTS(templates, defaultLang)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, warnings...)
	for file, src := range map[string]string{
		"api.ts": apiTS, "errors.ts": errorsTS, "runtime.ts": tsRuntime, "schemas.ts": schemasTS,
		"messages.ts": messagesTS(templates), "permissions.ts": permissionsTS, "queries.ts": queriesTS, "enums.ts": enumsTS,
		"resources.ts": resourcesTS, "settings.ts": settingsTS, "kit.ts": kitTS,
	} {
		res.Files[file] = []byte(Header + "\n\n" + src)
	}
	return res, nil
}

// tsGen 生成一个 API 的 TypeScript 客户端。
type tsGen struct {
	api      *rest.API
	registry huma.Registry
	groups   map[string][]*tsOp // 按分组的接口，由 client 填写；"" 是没有分组的接口
}

// errors 生成 errors.ts：每个包一个常量对象，键是去掉 Err 前缀的变量名。
func (t *tsGen) errors(groups []codeGroup, rename map[string]string) (string, error) {
	var b strings.Builder
	b.WriteString("// 业务错误码：与 ApiError.code 比较，或交给 isApiError(err, code)。\n")
	seen := map[string]string{}
	for _, grp := range groups {
		name := grp.pkg.Name()
		if n, ok := rename[grp.pkg.Path()]; ok {
			name = n
		}
		obj := pascal(strings.Split(name, "_")) + "Errors"
		if other, ok := seen[obj]; ok {
			return "", errors.Newf("clientgen: packages %s and %s would both generate %s; rename one with --rename %s=<name>",
				other, grp.pkg.Path(), obj, grp.pkg.Path())
		}
		seen[obj] = grp.pkg.Path()
		b.WriteString("\n/** " + grp.pkg.Path() + " 的错误码。 */\nexport const " + obj + " = {\n")
		for _, c := range grp.codes {
			b.WriteString(tsDoc(c.doc, "  "))
			b.WriteString("  " + strings.TrimPrefix(c.name, "Err") + ": " + strconv.Quote(c.value) + ",\n")
		}
		b.WriteString("} as const\n")
	}
	return b.String(), nil
}

// tsOp 是一个端点在客户端中的样子。
type tsOp struct {
	ep        rest.Endpoint
	op        *huma.Operation
	group     string // 为空时是客户端的直接方法
	method    string
	pathArgs  []tsParam
	params    []tsParam // 查询参数和请求头
	body      string    // JSON 请求体的类型
	bodyReq   bool
	form      string // multipart 表单的类型
	formName  string // 表单的具名类型
	inputName string // 查询参数、请求头和请求体的具名类型
	out       string // 响应体的类型，为空时没有响应体
	headers   []string
	events    string // 事件流的事件类型
	download  bool
}

// tsParam 是 TypeScript 客户端方法的一个参数。
type tsParam struct {
	name, key, in, typ, doc string
	required                bool
}

// client 生成客户端的全部接口，返回入口代码；分组的代码写入 res。
func (t *tsGen) client(res *Result) (string, error) {
	eps := t.api.Endpoints()
	slices.SortFunc(eps, func(a, b rest.Endpoint) int { return strings.Compare(a.OperationID, b.OperationID) })
	groups := map[string][]*tsOp{}
	var events strings.Builder
	for _, ep := range eps {
		o, err := t.analyze(ep, &events)
		if err == nil {
			t.inputs(o, &events)
		}
		var s skip
		if errors.As(err, &s) {
			res.Skipped = append(res.Skipped, ep.OperationID+": "+string(s))
			continue
		}
		if err != nil {
			return "", errors.Wrapf(err, "clientgen: %s", ep.OperationID)
		}
		groups[o.group] = append(groups[o.group], o)
	}
	t.groups = groups
	for _, o := range groups[""] {
		if _, ok := groups[o.method]; ok {
			return "", errors.Newf("clientgen: operation %s would collide with client.%s", o.ep.OperationID, o.method)
		}
	}

	var b strings.Builder
	b.WriteString("import { Runtime, type ClientOptions, type Download, type SessionLike, type StreamOptions } from \"./runtime\"\n\n")
	b.WriteString("export * from \"./errors\"\nexport { ApiError, isApiError, saveBlob, type ClientOptions, type Download, type SessionLike, type FieldError, type StreamOptions } from \"./runtime\"\n")
	b.WriteString(t.schemas())
	b.WriteString(events.String())
	b.WriteString("\n/** 创建客户端。 */\nexport function createClient(options: ClientOptions) {\n  const rt = new Runtime(options)\n  return {\n")
	for _, o := range groups[""] {
		b.WriteString(t.method(o, "    "))
	}
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		if name == "" {
			continue
		}
		b.WriteString("    /** operationId 以 " + groupSegment(groups[name][0].ep.OperationID) + "- 开头的接口。 */\n    " + name + ": {\n")
		for _, o := range groups[name] {
			b.WriteString(t.method(o, "      "))
		}
		b.WriteString("    },\n")
	}
	b.WriteString("  }\n}\n\n/** createClient 返回的客户端。 */\nexport type Client = ReturnType<typeof createClient>\n")
	return b.String(), nil
}

// analyze 分析端点 ep，返回生成方法需要的信息；事件类型写入 events。
func (t *tsGen) analyze(ep rest.Endpoint, events *strings.Builder) (*tsOp, error) {
	item := t.api.OpenAPI().Paths[ep.Path]
	var op *huma.Operation
	if item != nil {
		op = map[string]*huma.Operation{http.MethodGet: item.Get, http.MethodPost: item.Post, http.MethodPut: item.Put,
			http.MethodPatch: item.Patch, http.MethodDelete: item.Delete, http.MethodHead: item.Head}[ep.Method]
	}
	if op == nil {
		return nil, errors.Newf("operation %s %s not in the OpenAPI document", ep.Method, ep.Path)
	}
	parts := strings.Split(ep.OperationID, "-")
	o := &tsOp{ep: ep, op: op}
	if len(parts) == 1 {
		o.method = camel(parts)
	} else {
		o.group, o.method = camel(parts[:1]), camel(parts[1:])
	}
	taken := map[string]bool{}
	for _, name := range placeholders(ep.Path) {
		for _, p := range op.Parameters {
			if p.In == "path" && p.Name == name {
				arg := tsIdent(camel(strings.Split(strings.ReplaceAll(name, "_", "-"), "-")), taken)
				o.pathArgs = append(o.pathArgs, tsParam{name: arg, key: name, in: "path", typ: t.typ(p.Schema, ""), required: true})
			}
		}
	}
	for _, p := range op.Parameters {
		if p.In == "query" || p.In == "header" && !browserHeader(p.Name) {
			o.params = append(o.params, tsParam{key: p.Name, in: p.In, typ: t.typ(p.Schema, ""), doc: p.Description, required: p.Required})
		}
	}
	if rb := op.RequestBody; rb != nil {
		switch {
		case rb.Content["application/json"] != nil:
			o.body, o.bodyReq = t.typ(rb.Content["application/json"].Schema, ""), rb.Required
		case rb.Content["multipart/form-data"] != nil:
			o.form = t.typ(rb.Content["multipart/form-data"].Schema, "")
		default:
			return nil, skip("request body " + strings.Join(slices.Sorted(maps.Keys(rb.Content)), ", ") + " is not supported")
		}
	}
	switch {
	case ep.Events != nil:
		name := pascal(strings.Split(ep.OperationID, "-")) + "Event"
		var variants []string
		for _, ev := range slices.Sorted(maps.Keys(ep.Events)) {
			variants = append(variants, "{ event: "+strconv.Quote(sseEventName(ev))+"; data: "+t.typ(t.registry.Schema(ep.Events[ev], true, ""), "")+"; id?: string }")
		}
		events.WriteString("\n/** " + ep.OperationID + " 推送的事件，按 event 区分。 */\nexport type " + name + " =\n  | " + strings.Join(variants, "\n  | ") + "\n")
		o.events = name
	case ep.Output == reflect.TypeFor[huma.StreamResponse]():
		o.download = true
	default:
		resp := success(op)
		if resp == nil {
			break
		}
		if mt := resp.Content["application/json"]; mt != nil {
			o.out = t.typ(mt.Schema, "")
		} else if len(resp.Content) > 0 {
			return nil, skip("response " + strings.Join(slices.Sorted(maps.Keys(resp.Content)), ", ") + " is not supported")
		}
		for _, h := range slices.Sorted(maps.Keys(resp.Headers)) {
			if !strings.EqualFold(h, "Set-Cookie") { // 浏览器中的脚本读不到 Set-Cookie，cookie 由浏览器保存
				o.headers = append(o.headers, h)
			}
		}
	}
	return o, nil
}

// browserHeader 报告请求头是否由浏览器自己设置、脚本无权设置，例如 User-Agent、Cookie。
// 服务端读取它们（例如登录时记录设备），客户端的方法不把它们作为参数。
func browserHeader(name string) bool {
	switch strings.ToLower(name) {
	case "user-agent", "cookie", "host", "origin", "referer", "content-length", "connection", "accept-encoding":
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, "sec-") || strings.HasPrefix(lower, "proxy-")
}

// success 返回第一个 2xx 响应。
func success(op *huma.Operation) *huma.Response {
	for _, code := range slices.Sorted(maps.Keys(op.Responses)) {
		if len(code) == 3 && code[0] == '2' {
			return op.Responses[code]
		}
	}
	return nil
}

// inputs 为有查询参数、请求头或 multipart 表单的接口生成具名的输入类型，例如 ArticleListInput、ArticleCoverForm。
func (t *tsGen) inputs(o *tsOp, b *strings.Builder) {
	base := pascal(strings.Split(o.ep.OperationID, "-"))
	if o.form != "" {
		o.formName = base + "Form"
		b.WriteString("\n/** " + o.ep.OperationID + " 的表单。 */\nexport type " + o.formName + " = " + o.form + "\n")
	}
	if len(o.params) == 0 {
		return
	}
	o.inputName = base + "Input"
	b.WriteString("\n/** " + o.ep.OperationID + " 的参数。 */\nexport interface " + o.inputName + " {\n")
	for _, p := range o.params {
		opt := "?"
		if p.required {
			opt = ""
		}
		b.WriteString(tsDoc(p.doc, "  ") + "  " + tsKey(p.field()) + opt + ": " + p.typ + "\n")
	}
	if o.body != "" {
		opt := "?"
		if o.bodyReq {
			opt = ""
		}
		b.WriteString("  body" + opt + ": " + o.body + "\n")
	}
	if o.formName != "" {
		b.WriteString("  form: " + o.formName + "\n")
	}
	b.WriteString("}\n")
}

// field 返回参数在输入类型中的字段名：查询参数用原名，请求头转为 camelCase，例如 Idempotency-Key 得到 idempotencyKey。
func (p tsParam) field() string {
	if p.in == "header" {
		return camel(strings.Split(strings.ToLower(p.key), "-"))
	}
	return p.key
}

// method 生成一个接口方法。
func (t *tsGen) method(o *tsOp, indent string) string {
	var args, req []string
	for _, p := range o.pathArgs {
		args = append(args, p.name+": "+p.typ)
	}
	path := o.ep.Path
	for _, p := range o.pathArgs {
		path = strings.ReplaceAll(path, "{"+p.key+"}", "${encodeURIComponent("+p.name+")}")
	}
	req = append(req, "method: "+strconv.Quote(o.ep.Method), "path: `"+path+"`")
	if o.ep.Public {
		req = append(req, "public: true")
	}
	required := o.bodyReq || o.formName != ""
	query, headers := map[string]string{}, map[string]string{}
	for _, p := range o.params {
		required = required || p.required
		if p.in == "header" {
			headers[p.key] = "input." + p.field()
		} else {
			query[p.key] = "input[" + strconv.Quote(p.key) + "]"
		}
	}
	switch {
	case o.inputName != "":
		arg := "input: " + o.inputName
		if !required {
			arg += " = {}"
		}
		args = append(args, arg)
		if o.body != "" {
			req = append(req, "body: input.body")
		}
		if o.formName != "" {
			req = append(req, "form: input.form")
		}
	case o.body != "":
		opt := ""
		if !o.bodyReq {
			opt = "?"
		}
		args = append(args, "body"+opt+": "+o.body)
		req = append(req, "body")
	case o.formName != "":
		args = append(args, "form: "+o.formName)
		req = append(req, "form")
	}
	if len(query) > 0 {
		req = append(req, "query: { "+kv(query)+" }")
	}
	if len(headers) > 0 {
		req = append(req, "headers: { "+kv(headers)+" }")
	}
	r := "{ " + strings.Join(req, ", ") + " }"
	var ret, call string
	switch {
	case o.events != "":
		args = append(args, "options?: StreamOptions")
		names := make([]string, 0, len(o.ep.Events))
		for _, ev := range slices.Sorted(maps.Keys(o.ep.Events)) {
			names = append(names, strconv.Quote(sseEventName(ev)))
		}
		ret, call = "AsyncGenerator<"+o.events+">", "rt.stream<"+o.events+">("+r+", options, ["+strings.Join(names, ", ")+"])"
	case o.download:
		ret, call = "Promise<Download>", "rt.download("+r+")"
	case len(o.headers) > 0:
		names := make([]string, len(o.headers))
		fields := make([]string, len(o.headers))
		for i, h := range o.headers {
			key := tsKey(camel(strings.Split(strings.ToLower(h), "-")))
			names[i] = key + ": " + strconv.Quote(h)
			fields[i] = key + "?: string"
		}
		body := o.out
		if body == "" {
			body = "void"
		}
		ret = "Promise<{ body: " + body + "; headers: { " + strings.Join(fields, "; ") + " } }>"
		call = "rt.withHeaders<" + body + ">(" + r + ", { " + strings.Join(names, ", ") + " })"
	default:
		out := o.out
		if out == "" {
			out = "void"
		}
		ret, call = "Promise<"+out+">", "rt.request<"+out+">("+r+")"
	}
	doc := strings.TrimSpace(o.ep.Summary + "\n\n" + o.ep.Description)
	return tsDoc(doc+"\n\n"+o.ep.Method+" "+o.ep.Path, indent) + indent + o.method + ": (" + strings.Join(args, ", ") + "): " + ret + " =>\n" +
		indent + "  " + call + ",\n"
}

// sseEventName 将空 SSE 事件名归一化为默认的 message 事件名，与 runtime.ts 保持一致。
func sseEventName(ev string) string {
	if ev == "" {
		return "message"
	}
	return ev
}

// kv 把 m 写成按键排序的 TypeScript 对象字面量。
func kv(m map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, strconv.Quote(k)+": "+m[k])
	}
	return strings.Join(parts, ", ")
}

// schemas 按名称顺序生成 OpenAPI 中的全部命名类型。
func (t *tsGen) schemas() string {
	var b strings.Builder
	all := t.registry.Map()
	for _, name := range slices.Sorted(maps.Keys(all)) {
		s := all[name]
		if t.registry.TypeFromRef("#/components/schemas/"+name) == reflect.TypeFor[http.Cookie]() {
			continue // Set-Cookie 响应头的类型，客户端不返回这个响应头
		}
		b.WriteString("\n" + tsDoc(s.Description, ""))
		if s.Type == huma.TypeObject && len(s.OneOf)+len(s.AnyOf)+len(s.AllOf) == 0 && s.AdditionalProperties != true && !isSchema(s.AdditionalProperties) {
			b.WriteString("export interface " + tsName(name) + " " + t.object(s, "") + "\n")
		} else {
			b.WriteString("export type " + tsName(name) + " = " + t.typ(s, "") + "\n")
		}
	}
	return b.String()
}

// isSchema 报告 v 是否是 *huma.Schema。
func isSchema(v any) bool {
	_, ok := v.(*huma.Schema)
	return ok
}

// typ 返回 schema 的 TypeScript 类型；indent 是对象字段的缩进。
func (t *tsGen) typ(s *huma.Schema, indent string) string {
	if s == nil {
		return "unknown"
	}
	var ts string
	switch {
	case s.Ref != "":
		ts = tsName(strings.TrimPrefix(s.Ref, "#/components/schemas/"))
	case len(s.OneOf) > 0 || len(s.AnyOf) > 0:
		var parts []string
		for _, v := range append(slices.Clone(s.OneOf), s.AnyOf...) {
			parts = append(parts, t.typ(v, indent))
		}
		ts = strings.Join(parts, " | ")
	case len(s.AllOf) > 0:
		var parts []string
		for _, v := range s.AllOf {
			parts = append(parts, t.typ(v, indent))
		}
		ts = strings.Join(parts, " & ")
	case len(s.Enum) > 0:
		var parts []string
		for _, v := range s.Enum {
			b, _ := json.Marshal(v)
			parts = append(parts, string(b))
		}
		ts = strings.Join(parts, " | ")
	default:
		switch s.Type {
		case huma.TypeString:
			ts = "string"
			if s.Format == "binary" || s.ContentEncoding == "binary" {
				ts = "Blob"
			}
		case huma.TypeInteger, huma.TypeNumber:
			ts = "number"
		case huma.TypeBoolean:
			ts = "boolean"
		case huma.TypeArray:
			item := t.typ(s.Items, indent)
			if strings.ContainsAny(item, " |&") {
				item = "(" + item + ")"
			}
			ts = item + "[]"
		case huma.TypeObject:
			switch ap := s.AdditionalProperties.(type) {
			case *huma.Schema:
				ts = "Record<string, " + t.typ(ap, indent) + ">"
			case bool:
				if ap && len(s.Properties) == 0 {
					ts = "Record<string, unknown>"
				}
			}
			if ts == "" {
				ts = t.object(s, indent)
			}
		default:
			ts = "unknown"
		}
	}
	if s.Nullable && ts != "unknown" {
		ts += " | null"
	}
	return ts
}

// object 生成对象类型的字面量，字段按 OpenAPI 中的名称排序。
func (t *tsGen) object(s *huma.Schema, indent string) string {
	if len(s.Properties) == 0 {
		return "Record<string, never>"
	}
	var b strings.Builder
	b.WriteString("{\n")
	for _, name := range slices.Sorted(maps.Keys(s.Properties)) {
		p := s.Properties[name]
		opt := "?"
		if slices.Contains(s.Required, name) {
			opt = ""
		}
		b.WriteString(tsDoc(p.Description, indent+"  "))
		b.WriteString(indent + "  " + tsKey(name) + opt + ": " + t.typ(p, indent+"  ") + "\n")
	}
	b.WriteString(indent + "}")
	return b.String()
}

// camel 把 operationId 的各段连成 camelCase，例如 get-by-slug 得到 getBySlug。
func camel(parts []string) string {
	p := pascal(parts)
	if p == "" {
		return p
	}
	// 开头的缩写整体小写，例如 IDs 得到 ids，URL 得到 url。
	r := []rune(p)
	i := 0
	for i < len(r) && unicode.IsUpper(r[i]) && (i+1 == len(r) || unicode.IsUpper(r[i+1]) || i == 0) {
		r[i] = unicode.ToLower(r[i])
		i++
	}
	return string(r)
}

// tsName 把 schema 名转换为合法的 TypeScript 类型名。
func tsName(name string) string {
	var b strings.Builder
	for i, r := range name {
		if r == '_' || r == '$' || unicode.IsLetter(r) || i > 0 && unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// tsKey 在 name 不是合法标识符时加上引号。
func tsKey(name string) string {
	for i, r := range name {
		if !(r == '_' || r == '$' || unicode.IsLetter(r) || i > 0 && unicode.IsDigit(r)) {
			return strconv.Quote(name)
		}
	}
	return name
}

// tsIdent 返回不与 taken 和保留字冲突的参数名。
func tsIdent(name string, taken map[string]bool) string {
	for name == "" || taken[name] || tsReserved[name] {
		name += "_"
	}
	taken[name] = true
	return name
}

var tsReserved = map[string]bool{"body": true, "form": true, "input": true, "options": true, "default": true,
	"delete": true, "new": true, "class": true, "function": true, "var": true, "in": true, "for": true}

// tsDoc 把 doc 写成 JSDoc 注释。
func tsDoc(doc, indent string) string {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return ""
	}
	doc = strings.ReplaceAll(doc, "*/", "*\\/")
	lines := strings.Split(doc, "\n")
	if len(lines) == 1 {
		return indent + "/** " + lines[0] + " */\n"
	}
	var b strings.Builder
	b.WriteString(indent + "/**\n")
	for _, l := range lines {
		b.WriteString(strings.TrimRight(indent+" * "+l, " ") + "\n")
	}
	b.WriteString(indent + " */\n")
	return b.String()
}
