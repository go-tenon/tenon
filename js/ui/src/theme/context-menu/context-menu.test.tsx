import { readFileSync } from "node:fs"
import { dirname, resolve } from "node:path"
import { fileURLToPath } from "node:url"
import { describe, expect, it, vi } from "vitest"
import { zhCN } from "../../i18n/zh-CN"
import {
  CONTEXT_MENU_PRIORITY,
  type ContextMenuContribution,
  type ContextMenuSnapshot,
  formatShortcut,
  normalizeContextMenu,
  resolveContextMenuContribution,
} from "./model"
import { buildPrimitiveSections } from "./primitives"
import { collectContextMenuFromPath, registerContextMenu } from "./registry"

const baseCss = readFileSync(resolve(dirname(fileURLToPath(import.meta.url)), "../../base.css"), "utf8")

function t(id: keyof typeof zhCN): string {
  return zhCN[id]
}

function emptySnapshot(overrides: Partial<ContextMenuSnapshot> = {}): ContextMenuSnapshot {
  return {
    x: 100,
    y: 120,
    target: null,
    targetElement: null,
    selectionText: "",
    selectionRange: null,
    linkHref: null,
    linkElement: null,
    imageSrc: null,
    imageAlt: "",
    imageElement: null,
    editable: null,
    source: "pointer",
    ...overrides,
  }
}

describe("上下文菜单数据管线 normalizeContextMenu", () => {
  it("按优先级排序分段、合并同 id 分段，并自动将危险项归入底部独立分段", () => {
    const noop = () => {}
    const contributions: ContextMenuContribution[] = [
      {
        sections: [
          {
            id: "conversation",
            priority: CONTEXT_MENU_PRIORITY.primary,
            entries: [
              { type: "item", id: "reply", label: "回复", onSelect: noop },
              { type: "item", id: "delete", label: "删除", danger: true, onSelect: noop },
            ],
          },
          {
            id: "edit",
            priority: CONTEXT_MENU_PRIORITY.edit,
            entries: [{ type: "item", id: "copy", label: "复制", onSelect: noop }],
          },
        ],
      },
      {
        sections: [
          {
            id: "conversation",
            priority: CONTEXT_MENU_PRIORITY.primary,
            entries: [
              { type: "item", id: "reply", label: "外层重复回复", onSelect: noop },
              { type: "item", id: "archive", label: "归档", onSelect: noop },
            ],
          },
        ],
      },
    ]

    const result = normalizeContextMenu(contributions)
    expect(result.map((s) => s.id)).toEqual(["edit", "conversation", "__danger__"])
    expect(result[1].entries.map((e) => e.id)).toEqual(["reply", "archive"])
    expect((result[1].entries[0] as { label: string }).label).toBe("回复")
    expect(result[2].entries.map((e) => e.id)).toEqual(["delete"])
  })

  it("支持 mode=replace 截断更外层贡献，并裁剪空分组、空子菜单与空单选组", () => {
    const noop = () => {}
    const result = normalizeContextMenu([
      {
        mode: "replace",
        sections: [
          {
            id: "inner",
            entries: [
              { type: "item", id: "open", label: "打开", onSelect: noop },
              { type: "submenu", id: "empty-sub", label: "空子菜单", entries: () => [] },
              { type: "radio-group", id: "empty-radio", value: "", options: [], onChange: noop },
            ],
          },
          { id: "empty-sec", entries: [] },
        ],
      },
      {
        sections: [{ id: "outer", entries: [{ type: "item", id: "outer-item", label: "外层", onSelect: noop }] }],
      },
    ])

    expect(result).toHaveLength(1)
    expect(result[0].id).toBe("inner")
    expect(result[0].entries.map((e) => e.id)).toEqual(["open"])
  })

  it("简写 resolveContextMenuContribution 兼容数组与空值", () => {
    const noop = () => {}
    expect(resolveContextMenuContribution(null)).toBeNull()
    expect(resolveContextMenuContribution([])).toBeNull()

    const fromEntries = resolveContextMenuContribution([{ type: "item", id: "a", label: "A", onSelect: noop }])
    expect(fromEntries?.sections).toHaveLength(1)
    expect(fromEntries?.sections[0].entries).toHaveLength(1)

    const fromSections = resolveContextMenuContribution([
      { id: "s1", entries: [{ type: "item", id: "a", label: "A", onSelect: noop }] },
    ])
    expect(fromSections?.sections[0].id).toBe("s1")
  })
})

describe("快捷键格式化 formatShortcut", () => {
  it("按平台格式化修饰键", () => {
    expect(formatShortcut("Mod+C", true)).toBe("⌘C")
    expect(formatShortcut("Mod+Shift+K", true)).toBe("⌘⇧K")
    expect(formatShortcut("Mod+C", false)).toBe("Ctrl+C")
    expect(formatShortcut("Mod+Shift+K", false)).toBe("Ctrl+Shift+K")
  })
})

describe("内置原语 buildPrimitiveSections", () => {
  it("非输入态有选区与链接时自动产出复制和链接操作", () => {
    const sections = buildPrimitiveSections(
      emptySnapshot({
        selectionText: "订单编号 #1001",
        linkHref: "https://example.com/orders/1001",
      }),
      t,
    )
    expect(sections.map((s) => s.id)).toEqual(["tenon.selection", "tenon.link"])
    expect(sections[0].entries[0].id).toBe("tenon.primitive.copy")
    expect(sections[1].entries.map((e) => e.id)).toEqual(["tenon.primitive.open_link", "tenon.primitive.copy_link"])
  })

  it("可编辑控件按只读与选区状态准确计算剪切、复制、粘贴与全选可用态", () => {
    const fakeInput = { focus: vi.fn() } as unknown as HTMLInputElement
    const sections = buildPrimitiveSections(
      emptySnapshot({
        editable: {
          element: fakeInput,
          isContentEditable: false,
          readOnly: false,
          disabled: false,
          hasSelection: false,
          selectedText: "",
          selectionStart: 3,
          selectionEnd: 3,
          canSelectAll: true,
        },
      }),
      t,
    )
    expect(sections).toHaveLength(1)
    expect(sections[0].id).toBe("tenon.edit")
    const byId = Object.fromEntries(sections[0].entries.map((e) => [e.id, e]))
    expect((byId["tenon.primitive.cut"] as { disabled?: boolean }).disabled).toBe(true)
    expect((byId["tenon.primitive.copy"] as { disabled?: boolean }).disabled).toBe(true)
    expect((byId["tenon.primitive.paste"] as { disabled?: boolean }).disabled).toBe(false)
    expect((byId["tenon.primitive.select_all"] as { disabled?: boolean }).disabled).toBe(false)
  })
})

describe("节点注册表与样式完整性", () => {
  it("无 DOM 环境下 collectContextMenuFromPath 安全返回空集合且注销生效", () => {
    class FakeElement {}
    const origHTMLElement = globalThis.HTMLElement
    // 仅在单测中临时注入最小 HTMLElement 构造器，验证 WeakMap 冒泡采集与注销。
    globalThis.HTMLElement = FakeElement as unknown as typeof HTMLElement
    try {
      const inner = new FakeElement() as unknown as HTMLElement
      const outer = new FakeElement() as unknown as HTMLElement
      const unsubInner = registerContextMenu(inner, () => ({
        sections: [{ id: "inner", entries: [{ type: "item", id: "i", label: "内层", onSelect: () => {} }] }],
      }))
      const unsubOuter = registerContextMenu(outer, () => ({
        sections: [{ id: "outer", entries: [{ type: "item", id: "o", label: "外层", onSelect: () => {} }] }],
      }))

      const collected = collectContextMenuFromPath([inner, outer], emptySnapshot())
      expect(collected.contributions).toHaveLength(2)
      expect(collected.highlightTarget).toBe(inner)

      unsubInner()
      const afterUnsub = collectContextMenuFromPath([inner, outer], emptySnapshot())
      expect(afterUnsub.contributions).toHaveLength(1)
      expect(afterUnsub.highlightTarget).toBe(outer)
      unsubOuter()
    } finally {
      globalThis.HTMLElement = origHTMLElement
    }
  })

  it("base.css 定义了上下文菜单与语义主体高亮样式", () => {
    expect(baseCss).toContain(".tn-context-menu-dropdown")
    expect(baseCss).toContain(".tn-context-menu-shortcut")
    expect(baseCss).toContain('[data-context-menu-open="true"]')
  })
})
