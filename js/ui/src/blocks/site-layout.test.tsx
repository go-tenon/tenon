import { createMemoryHistory, createRootRoute } from "@tanstack/react-router"
import { renderToStaticMarkup } from "react-dom/server"
import { describe, expect, it } from "vitest"
import { AppRoot, createApp } from "../app/app"
import { UIProvider } from "../theme/provider"
import { SiteLayout } from "./site-layout"

describe("SiteLayout", () => {
  it("无导航项时窄屏不渲染空抽屉并在顶栏直接展示操作区", async () => {
    const rootRoute = createRootRoute({
      component: () => <SiteLayout brand="Tenon" actions={<button type="button">登录</button>} />,
    })
    const app = createApp({
      id: "site-layout-test",
      routeTree: rootRoute,
      router: { history: createMemoryHistory({ initialEntries: ["/"] }) },
    })
    await app.router.load()
    const html = renderToStaticMarkup(
      <UIProvider env="test">
        <AppRoot app={app} />
      </UIProvider>,
    )
    app.dispose()
    expect(html).toContain("登录")
    expect(html).not.toContain("tn-site-nav")
  })
})
