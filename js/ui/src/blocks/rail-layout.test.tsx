import { readFileSync } from "node:fs"
import { dirname, resolve } from "node:path"
import { fileURLToPath } from "node:url"
import { createSession } from "@go-tenon/client"
import { createMemoryHistory, createRootRoute, createRoute, Outlet } from "@tanstack/react-router"
import { renderToStaticMarkup } from "react-dom/server"
import { describe, expect, it } from "vitest"
import { AppRoot, createApp } from "../app/app"
import { UIProvider } from "../theme/provider"
import { RailLayout } from "./rail-layout"

const stylesCss = readFileSync(resolve(dirname(fileURLToPath(import.meta.url)), "../styles.css"), "utf8")

/** 构造带收件箱与设置分组的最小 RailLayout 应用并输出静态 HTML，用于校验图标栏、横幅外层容器与权限裁剪结果。 */
async function renderRail(opts: {
  initialEntry: string
  permissions: string[]
  settingsProp?: string
  navWidth?: number
  settingsNavWidth?: number
  banner?: React.ReactNode
}) {
  const rootRoute = createRootRoute({
    component: () => (
      <RailLayout
        title="Acme"
        settings={opts.settingsProp}
        navWidth={opts.navWidth}
        settingsNavWidth={opts.settingsNavWidth}
        banner={opts.banner}
        railBottom={<span data-testid="rail-bottom">bottom-slot</span>}
        user={<span data-testid="rail-user">user-slot</span>}
      />
    ),
  })
  const inboxRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: "/inbox",
    staticData: { title: "收件箱", icon: "inbox", order: 1 },
    component: () => <div>inbox-body</div>,
  })
  const settingsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: "/settings",
    staticData: { title: "设置", icon: "settings", order: 9 },
    component: () => <Outlet />,
  })
  const generalRoute = createRoute({
    getParentRoute: () => settingsRoute,
    path: "/general",
    staticData: { title: "常规设置", icon: "settings", order: 0, permission: "settings:manage" },
    component: () => <div>general-body</div>,
  })
  const routeTree = rootRoute.addChildren([inboxRoute, settingsRoute.addChildren([generalRoute])])
  const session = createSession({ load: async () => ({ account: "u1" }) })
  await session.restore()
  const app = createApp({
    id: "rail-layout-test",
    routeTree,
    session,
    permissions: async () => opts.permissions,
    router: { history: createMemoryHistory({ initialEntries: [opts.initialEntry] }) },
  })
  await app.permissions()
  await app.router.load()
  const html = renderToStaticMarkup(
    <UIProvider env="test">
      <AppRoot app={app} />
    </UIProvider>,
  )
  app.dispose()
  return html
}

describe("RailLayout", () => {
  it("将设置入口固定渲染在图标栏底部 railBottom 与 user 之间，且不出现在中部模块区", async () => {
    const html = await renderRail({ initialEntry: "/inbox", permissions: ["settings:manage"] })
    const modulesMatch = html.match(/class="[^"]*tn-rail-modules[^"]*">([\s\S]*?)<\/div><div class="tn-rail-footer">/)
    const footerMatch = html.match(/class="tn-rail-footer">([\s\S]*?)<\/div><\/nav>/)

    expect(modulesMatch?.[1]).toContain('aria-label="收件箱"')
    expect(modulesMatch?.[1]).not.toContain('aria-label="设置"')

    const footer = footerMatch?.[1] ?? ""
    const bottomIndex = footer.indexOf("bottom-slot")
    const settingsIndex = footer.indexOf('aria-label="设置"')
    const userIndex = footer.indexOf("user-slot")
    expect(bottomIndex).toBeGreaterThan(-1)
    expect(settingsIndex).toBeGreaterThan(bottomIndex)
    expect(userIndex).toBeGreaterThan(settingsIndex)
  })

  it("进入设置页时高亮底部设置按钮并支持末尾带斜杠的 settings 路径", async () => {
    const html = await renderRail({
      initialEntry: "/settings/general",
      permissions: ["settings:manage"],
      settingsProp: "/settings/",
    })
    const footerMatch = html.match(/class="tn-rail-footer">([\s\S]*?)<\/div><\/nav>/)
    const footer = footerMatch?.[1] ?? ""

    expect(footer).toContain('aria-label="设置"')
    expect(footer).toContain('aria-current="page"')
    expect(html).toContain("general-body")
  })

  it("当前用户对设置下全部子页均无权限时自动隐藏底部设置入口", async () => {
    const html = await renderRail({ initialEntry: "/inbox", permissions: [] })
    const footerMatch = html.match(/class="tn-rail-footer">([\s\S]*?)<\/div><\/nav>/)

    expect(footerMatch?.[1]).not.toContain('aria-label="设置"')
  })

  it("无论是否传入 banner，均保持 tn-rail-shell 外层结构稳定以避免子路由重挂", async () => {
    const withoutBanner = await renderRail({ initialEntry: "/inbox", permissions: [] })
    expect(withoutBanner).toContain('<div class="tn-rail-shell"><div class="tn-rail"')
    expect(withoutBanner).not.toContain('class="tn-rail-banner"')

    const withBanner = await renderRail({
      initialEntry: "/inbox",
      permissions: [],
      banner: <div>notice-bar</div>,
    })
    expect(withBanner).toContain('<div class="tn-rail-shell"><div class="tn-rail-banner"><div>notice-bar</div></div>')
    expect(withBanner).toContain('<div class="tn-rail"')
  })

  it("支持为设置页单独设置二级导航宽度，未设置时沿用 navWidth", async () => {
    const inboxHtml = await renderRail({
      initialEntry: "/inbox",
      permissions: ["settings:manage"],
      navWidth: 200,
      settingsNavWidth: 240,
    })
    expect(inboxHtml).toContain("--tn-rail-secondary:200px")

    const settingsHtml = await renderRail({
      initialEntry: "/settings/general",
      permissions: ["settings:manage"],
      navWidth: 200,
      settingsNavWidth: 240,
    })
    expect(settingsHtml).toContain("--tn-rail-secondary:240px")

    const fallbackHtml = await renderRail({
      initialEntry: "/settings/general",
      permissions: ["settings:manage"],
      navWidth: 200,
    })
    expect(fallbackHtml).toContain("--tn-rail-secondary:200px")
  })

  it("二级导航链接强制单行省略，样式约束覆盖内置项与自定义 nav 插槽项", async () => {
    const html = await renderRail({
      initialEntry: "/settings/general",
      permissions: ["settings:manage"],
    })
    expect(html).toContain('data-no-wrap="true"')
    expect(stylesCss).toContain(".tn-rail-secondary .mantine-NavLink-body")
    expect(stylesCss).toContain(".tn-rail-secondary .mantine-NavLink-label")
    expect(stylesCss).toContain(".tn-rail-secondary .mantine-NavLink-section")
  })
})
