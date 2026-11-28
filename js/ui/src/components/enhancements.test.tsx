import { MantineProvider } from "@mantine/core"
import type { ReactNode } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { describe, expect, it } from "vitest"
import { UIProvider } from "../theme/provider"
import { EmptyState } from "./empty-state"
import { FormSection } from "./form-section"
import { MenuBadge } from "./menu-badge"
import { RowActions } from "./row-actions"
import { MetricStrip, StatDeltaBadge } from "./stat-card"
import { StatusDot } from "./status-dot"

function render(node: ReactNode): string {
  return renderToStaticMarkup(<MantineProvider>{node}</MantineProvider>)
}

describe("UI base enhancement components", () => {
  it("renders StatusDot with optional children or aria-label dot", () => {
    const withText = render(<StatusDot color="green">在线</StatusDot>)
    expect(withText).toContain("tn-status-dot")
    expect(withText).toContain("在线")

    const dotOnly = render(<StatusDot color="red" label="断开" />)
    expect(dotOnly).toContain("tn-status-dot-mark")
    expect(dotOnly).toContain('aria-label="断开"')
    expect(dotOnly).not.toContain("断开<")
  })

  it("renders MenuBadge danger and muted variants with optional cap", () => {
    expect(renderToStaticMarkup(<MenuBadge value={undefined} />)).toBe("")
    expect(render(<MenuBadge value={120} max={99} />)).toContain("99+")
    const muted = render(<MenuBadge value={120} variant="muted" max={99} />)
    expect(muted).toContain("99+")
    expect(muted).toContain("tabular-nums")
  })

  it("renders EmptyState, FormSection, RowActions, StatDeltaBadge, and MetricStrip", () => {
    const empty = render(<EmptyState title="暂无记录" description="请先创建" fill />)
    expect(empty).toContain("暂无记录")
    expect(empty).toContain("--tn-canvas")

    const section = render(
      <FormSection title="基本设置" description="配置说明">
        <span>body</span>
      </FormSection>,
    )
    expect(section).toContain("基本设置")
    expect(section).toContain("body")

    const rowActions = renderToStaticMarkup(
      <UIProvider env="test">
        <RowActions onEdit={() => {}} actions={[{ label: "删除", danger: true, onClick: () => {} }]} />
      </UIProvider>,
    )
    expect(rowActions).toContain("编辑")

    const badge = render(<StatDeltaBadge delta={{ value: -10, label: "-10%", invert: true }} />)
    expect(badge).toContain("-10%")

    const strip = render(
      <MetricStrip
        items={[
          { key: "total", label: "会话数", value: 42, active: true, onClick: () => {} },
          { key: "avg", label: "响应时长", value: "12s", delta: { value: -2, invert: true } },
        ]}
      />,
    )
    expect(strip).toContain("tn-metric-strip")
    expect(strip).toContain('data-active="true"')
    expect(strip).toContain("响应时长")
  })
})
