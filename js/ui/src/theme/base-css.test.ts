import { readFileSync } from "node:fs"
import { dirname, resolve } from "node:path"
import { fileURLToPath } from "node:url"
import { describe, expect, it } from "vitest"

const uiSrcDir = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const baseCss = readFileSync(resolve(uiSrcDir, "base.css"), "utf8")
const stylesCss = readFileSync(resolve(uiSrcDir, "styles.css"), "utf8")

const CORE_SELECTORS = [
  ".tn-site",
  ".tn-site-header",
  ".tn-site-header-inner",
  ".tn-site-brand",
  ".tn-site-nav",
  ".tn-site-main",
  ".tn-site-footer",
  ".tn-docs",
  ".tn-prose",
  ".tn-auth",
  ".tn-auth-split",
  ".tn-error",
  ".tn-avatar",
  ".tn-page-header",
  ".tn-table-card",
  ".tn-dl",
  ".tn-stat-card",
  ".tn-metric-strip",
  ".tn-status-dot-mark",
  ".tn-loading-stage",
  ".tn-loading-overlay",
  ".tn-brand",
]

const HEAVY_CSS_IMPORTS = [
  "@mantine/notifications",
  "@mantine/nprogress",
  "@mantine/spotlight",
  "@mantine/dates",
  "mantine-datatable",
]

describe("base.css 与 @go-tenon/ui/core 样式完整性", () => {
  it("base.css 仅引入 Mantine 核心样式，不含重型可选依赖样式", () => {
    expect(baseCss).toContain('@import "@mantine/core/styles.css";')
    for (const pkg of HEAVY_CSS_IMPORTS) {
      expect(baseCss).not.toContain(pkg)
    }
  })

  it("@go-tenon/ui/core 关键布局与基础组件选择器均定义在 base.css 中", () => {
    for (const selector of CORE_SELECTORS) {
      expect(baseCss, `base.css 缺少 ${selector}`).toContain(selector)
    }
  })

  it("已下沉到 base.css 的选择器不在 styles.css 中重复定义", () => {
    for (const selector of CORE_SELECTORS) {
      const pattern = new RegExp(`^${selector.replace(".", "\\.")}(?=[\\s.,:[{])`, "m")
      expect(stylesCss, `styles.css 重复定义了 ${selector}`).not.toMatch(pattern)
    }
  })

  it("弹出层与下拉菜单在 base.css 中限制最大宽度不超过视口", () => {
    expect(baseCss).toContain(".mantine-Popover-dropdown")
    expect(baseCss).toContain(".mantine-Menu-dropdown")
    expect(baseCss).toContain("max-width: calc(100vw - 16px);")
  })

  it("按钮按下态在 base.css 中使用独立 translate 属性并在禁用态关闭", () => {
    expect(baseCss).toContain(".tn-active:active:not(:disabled, [data-disabled], [data-loading])")
    expect(baseCss).toContain("translate: 0 calc(0.0625rem * var(--mantine-scale));")
    expect(baseCss).toContain("fieldset:disabled .tn-active:active")
  })
})
