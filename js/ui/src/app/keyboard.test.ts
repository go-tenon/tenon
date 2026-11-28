import { afterEach, describe, expect, it } from "vitest"
import { isTypingTarget } from "./keyboard"

describe("isTypingTarget", () => {
  const origHTMLElement = globalThis.HTMLElement

  afterEach(() => {
    if (origHTMLElement === undefined) {
      Reflect.deleteProperty(globalThis, "HTMLElement")
    } else {
      globalThis.HTMLElement = origHTMLElement
    }
  })

  it("identifies inputs, contenteditable, and dialog/menu scopes as typing targets", () => {
    class FakeElement {
      tagName: string
      isContentEditable: boolean
      inScope: boolean

      constructor(tagName: string, opts: { editable?: boolean; inScope?: boolean } = {}) {
        this.tagName = tagName
        this.isContentEditable = Boolean(opts.editable)
        this.inScope = Boolean(opts.inScope)
      }

      closest(): unknown {
        return this.inScope ? this : null
      }
    }

    globalThis.HTMLElement = FakeElement as unknown as typeof HTMLElement

    expect(isTypingTarget(new FakeElement("INPUT") as unknown as EventTarget)).toBe(true)
    expect(isTypingTarget(new FakeElement("TEXTAREA") as unknown as EventTarget)).toBe(true)
    expect(isTypingTarget(new FakeElement("SELECT") as unknown as EventTarget)).toBe(true)
    expect(isTypingTarget(new FakeElement("DIV", { editable: true }) as unknown as EventTarget)).toBe(true)
    expect(isTypingTarget(new FakeElement("SPAN", { inScope: true }) as unknown as EventTarget)).toBe(true)
    expect(isTypingTarget(new FakeElement("DIV") as unknown as EventTarget)).toBe(false)
    expect(isTypingTarget(null)).toBe(false)
  })
})
