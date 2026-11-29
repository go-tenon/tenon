import { describe, expect, it } from "vitest"
import { createUiTheme, type Preset } from "./theme"

const PRESETS: Preset[] = ["compact", "comfortable", "spacious"]

describe("主题组件默认配置", () => {
  it("所有预设下浮层与状态点均采用移动端安全默认值", () => {
    for (const preset of PRESETS) {
      const theme = createUiTheme({ preset })
      const components = theme.components ?? {}

      expect(components.Popover?.defaultProps).toMatchObject({
        floatingStrategy: "fixed",
        middlewares: { flip: true, shift: { padding: 8 } },
      })
      expect(components.Combobox?.defaultProps).toMatchObject({
        position: "bottom-start",
      })
      expect(components.Tooltip?.defaultProps).toMatchObject({
        floatingStrategy: "fixed",
      })
      expect(components.Indicator?.defaultProps).toMatchObject({
        zIndex: 1,
      })
    }
  })

  it("所有预设均使用独立的 tn-active 按下态类名", () => {
    for (const preset of PRESETS) {
      const theme = createUiTheme({ preset })
      expect(theme.activeClassName).toBe("tn-active")
    }
  })
})
