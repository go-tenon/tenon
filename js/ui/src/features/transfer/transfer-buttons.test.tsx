import { createMemoryHistory, createRootRoute } from "@tanstack/react-router"
import { renderToStaticMarkup } from "react-dom/server"
import { describe, expect, it } from "vitest"
import { AppRoot, createApp } from "../../app/app"
import { UIProvider } from "../../theme/provider"
import { ExportButton } from "./transfer-buttons"

describe("ExportButton", () => {
  it("iconOnly 模式下仅渲染带 aria-label 的图标按钮", async () => {
    const rootRoute = createRootRoute({
      component: () => (
        <ExportButton
          iconOnly
          title="导出全部"
          source={{
            start: async () => ({ id: "op-1" }),
            progress: () =>
              async function* () {
                yield {
                  event: "done",
                  data: { id: "op-1", status: "completed", processed: 0, total: 0, failed: 0 },
                }
              },
          }}
        />
      ),
    })
    const app = createApp({
      id: "transfer-test",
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
    expect(html).toContain('aria-label="导出全部"')
    expect(html).not.toContain(">导出全部<")
  })
})
