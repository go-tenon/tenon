import { createSession } from "@go-tenon/client"
import { createMemoryHistory, createRootRoute } from "@tanstack/react-router"
import { renderToStaticMarkup } from "react-dom/server"
import { describe, expect, it } from "vitest"
import { AppRoot, createApp } from "../app/app"
import { UIProvider } from "../theme/provider"
import { SwitchAccountNotice } from "./auth-layout"
import { isChunkLoadError, RouteError, TenantRouteError } from "./error-page"

async function renderWithSession(signedIn: boolean, element: () => React.ReactNode): Promise<string> {
  const session = createSession({ load: async () => (signedIn ? { account: "u1" } : null) })
  if (signedIn) await session.signIn({ account: "u1" })
  const rootRoute = createRootRoute({ component: element })
  const app = createApp({
    id: "tenant-error-test",
    routeTree: rootRoute,
    session,
    homePath: "/workspaces",
    router: { history: createMemoryHistory({ initialEntries: ["/"] }) },
  })
  await app.router.load()
  const html = renderToStaticMarkup(
    <UIProvider env="test">
      <AppRoot app={app} />
    </UIProvider>,
  )
  app.dispose()
  return html
}

describe("TenantRouteError & SwitchAccountNotice", () => {
  it("普通已登录遇到 404 时展示当前账号与切换账号、前往我的工作区按钮", async () => {
    const err = { status: 404, fields: [], code: "tenant.not_found", message: "工作区不存在" }
    const html = await renderWithSession(true, () => (
      <TenantRouteError
        error={err}
        reset={() => {}}
        account={{ name: "张三", email: "owner@demo.com" }}
        workspacesTo="/workspaces"
      />
    ))
    expect(html).toContain("无法访问此工作区")
    expect(html).toContain("张三 (owner@demo.com)")
    expect(html).toContain("切换账号登录")
    expect(html).toContain("前往我的工作区")
  })

  it("代为登录态遇到 404 时展示退出代为登录并重试按钮", async () => {
    const err = { status: 404, fields: [], code: "tenant.not_found", message: "工作区不存在" }
    const html = await renderWithSession(true, () => (
      <TenantRouteError
        error={err}
        reset={() => {}}
        account={{ name: "张三", email: "owner@demo.com", impersonation: true }}
        onExitImpersonation={async () => {}}
      />
    ))
    expect(html).toContain("当前处于其他工作区的代为登录会话")
    expect(html).toContain("退出代为登录并重试")
    expect(html).toContain("切换账号登录")
  })

  it("403 停用工作区时展示服务端说明和切换账号按钮", async () => {
    const err = { status: 403, fields: [], code: "tenant.disabled", detail: "这个工作区已停用" }
    const html = await renderWithSession(true, () => (
      <TenantRouteError
        error={err}
        reset={() => {}}
        account={{ name: "张三", email: "owner@demo.com" }}
        workspacesTo="/workspaces"
      />
    ))
    expect(html).toContain("403")
    expect(html).toContain("这个工作区已停用")
    expect(html).toContain("切换账号登录")
    expect(html).toContain("前往我的工作区")
  })

  it("500 错误委托给默认 RouteError", async () => {
    const err = { status: 500, fields: [], code: "internal", message: "boom" }
    const html = await renderWithSession(true, () => (
      <TenantRouteError error={err} reset={() => {}} account={{ name: "张三", email: "owner@demo.com" }} />
    ))
    expect(html).toContain("出了点问题")
    expect(html).toContain("重试")
  })

  it("SwitchAccountNotice 仅在已登录或有账号信息时渲染当前身份和返回链接", async () => {
    const signedInHtml = await renderWithSession(true, () => (
      <SwitchAccountNotice name="张三" email="owner@demo.com" continueTo="/workspaces" />
    ))
    expect(signedInHtml).toContain("当前已登录 张三 (owner@demo.com)")
    expect(signedInHtml).toContain("返回当前账号")

    const signedOutHtml = await renderWithSession(false, () => <SwitchAccountNotice continueTo="/workspaces" />)
    expect(signedOutHtml).not.toContain("切换当前会话")
  })

  it("RouteError 识别动态代码块失效错误并提示刷新载入新版本", async () => {
    expect(isChunkLoadError(new TypeError("Failed to fetch dynamically imported module: https://x/assets/a.js"))).toBe(
      true,
    )
    expect(isChunkLoadError(new Error("Importing a module script failed."))).toBe(true)
    expect(isChunkLoadError(new Error("Unable to preload CSS for /assets/a.css"))).toBe(true)
    expect(isChunkLoadError(new Error("普通运行时错误"))).toBe(false)

    const html = await renderWithSession(true, () => (
      <RouteError
        error={new TypeError("Failed to fetch dynamically imported module: /app/assets/x.js")}
        reset={() => {}}
      />
    ))
    expect(html).toContain("页面已更新")
    expect(html).toContain("应用刚刚发布了新版本，刷新页面后继续使用。")
    expect(html).toContain("刷新")
    expect(html).not.toContain('class="tn-error-code"')
  })
})
