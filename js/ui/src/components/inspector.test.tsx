import { readFileSync } from "node:fs"
import { dirname, resolve } from "node:path"
import { fileURLToPath } from "node:url"
import { Badge, Group, MantineProvider, SegmentedControl, Select, Stack, Switch, Text, Textarea } from "@mantine/core"
import type { ReactNode } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { describe, expect, it } from "vitest"
import { Inspector, InspectorField, InspectorSection } from "./inspector"

const stylesCss = readFileSync(resolve(dirname(fileURLToPath(import.meta.url)), "../styles.css"), "utf8")

function render(node: ReactNode): string {
  return renderToStaticMarkup(<MantineProvider>{node}</MantineProvider>)
}

describe("InspectorField 顶对齐布局", () => {
  it("align=start 渲染 data-align=start，且首行为表单控件与非控件内容具有可区分的 DOM 类名", () => {
    const badges = render(
      <Inspector>
        <InspectorSection title="联系人">
          <InspectorField label="渠道身份" align="start">
            <Group gap={4}>
              <Badge size="xs">网页插件</Badge>
            </Group>
          </InspectorField>
        </InspectorSection>
      </Inspector>,
    )
    expect(badges).toContain('data-align="start"')
    expect(badges).toContain("tn-inspector-field-label")
    expect(badges).toContain("tn-inspector-field-value")
    expect(badges).toContain("mantine-Badge-root")
    expect(badges).not.toContain("mantine-InputWrapper-root")

    const switchField = render(
      <Inspector>
        <InspectorField label="VIP" align="start">
          <Switch size="xs" label="是" checked readOnly />
        </InspectorField>
      </Inspector>,
    )
    expect(switchField).toContain("mantine-Switch-root")
    expect(switchField).not.toContain("mantine-InputWrapper-root")

    const selectField = render(
      <Inspector>
        <InspectorField label="语言" align="start">
          <Select data={["zh-CN", "en"]} value="zh-CN" onChange={() => {}} />
          <Text size="xs">已手动指定</Text>
        </InspectorField>
      </Inspector>,
    )
    expect(selectField).toContain("mantine-InputWrapper-root")

    const textareaField = render(
      <Inspector>
        <InspectorField label="说明" align="start">
          <Stack gap={6}>
            <Textarea value="内容" onChange={() => {}} />
          </Stack>
        </InspectorField>
      </Inspector>,
    )
    expect(textareaField).toContain("mantine-Stack-root")
    expect(textareaField).toContain("mantine-InputWrapper-root")

    const segmentedField = render(
      <Inspector>
        <InspectorField label="可见范围" align="start">
          <SegmentedControl size="xs" data={["全部", "仅成员"]} value="全部" onChange={() => {}} />
        </InspectorField>
      </Inspector>,
    )
    expect(segmentedField).toContain("mantine-SegmentedControl-root")
  })

  it("styles.css 为顶对齐值区补充首行下移并在首行为表单控件时归零", () => {
    expect(stylesCss).toContain('.tn-inspector-field[data-align="start"] .tn-inspector-field-label')
    expect(stylesCss).toContain('.tn-inspector-field[data-align="start"] .tn-inspector-field-value')
    expect(stylesCss).toContain(".mantine-InputWrapper-root")
    expect(stylesCss).toContain(".mantine-SegmentedControl-root")
  })
})
