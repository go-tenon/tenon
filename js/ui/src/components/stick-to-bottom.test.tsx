import { MantineProvider } from "@mantine/core"
import type { ReactNode } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { describe, expect, it } from "vitest"
import { captureTailSnapshot, findTailAdded, type StickToBottom, useStickToBottom } from "./stick-to-bottom"

interface Msg {
  id: string
  mine: boolean
  text?: string
}

function Probe({ items }: { items: Msg[] }): ReactNode {
  const stick: StickToBottom = useStickToBottom({
    ready: true,
    items,
    getKey: (m) => m.id,
    isOwn: (m) => m.mine,
  })
  return (
    <div ref={stick.scroller} onScroll={stick.onScroll}>
      <span data-show={String(stick.showScrollDown)} data-unseen={stick.unseenCount} />
    </div>
  )
}

describe("useStickToBottom", () => {
  it("renders initial state safely in SSR without crashing", () => {
    const html = renderToStaticMarkup(
      <MantineProvider>
        <Probe items={[{ id: "1", mine: false }]} />
      </MantineProvider>,
    )
    expect(html).toContain('data-show="false"')
    expect(html).toContain('data-unseen="0"')
  })
})

describe("findTailAdded", () => {
  const keyOf = (m: Msg) => m.id

  it("ignores prepended history items when getKey is provided", () => {
    const prev = captureTailSnapshot(
      [
        { id: "10", mine: false },
        { id: "11", mine: true },
      ],
      keyOf,
    )
    const next: Msg[] = [
      { id: "1", mine: false },
      { id: "2", mine: false },
      { id: "10", mine: false },
      { id: "11", mine: true },
    ]
    expect(findTailAdded(next, prev, keyOf)).toEqual([])
  })

  it("returns only newly appended tail items when prepend and append happen together", () => {
    const prev = captureTailSnapshot(
      [
        { id: "10", mine: false },
        { id: "11", mine: false },
      ],
      keyOf,
    )
    const next: Msg[] = [
      { id: "8", mine: false },
      { id: "9", mine: false },
      { id: "10", mine: false },
      { id: "11", mine: false },
      { id: "12", mine: false },
      { id: "13", mine: true },
    ]
    expect(findTailAdded(next, prev, keyOf).map(keyOf)).toEqual(["12", "13"])
  })

  it("ignores in-place updates of existing items", () => {
    const prev = captureTailSnapshot(
      [
        { id: "1", mine: false, text: "raw" },
        { id: "2", mine: false, text: "raw" },
      ],
      keyOf,
    )
    const next: Msg[] = [
      { id: "1", mine: false, text: "translated" },
      { id: "2", mine: false, text: "translated" },
    ]
    expect(findTailAdded(next, prev, keyOf)).toEqual([])
  })

  it("handles tail removal with or without new items", () => {
    const prev = captureTailSnapshot(
      [
        { id: "1", mine: false },
        { id: "2", mine: false },
      ],
      keyOf,
    )
    expect(findTailAdded([{ id: "1", mine: false }], prev, keyOf)).toEqual([])
    expect(
      findTailAdded(
        [
          { id: "1", mine: false },
          { id: "3", mine: false },
        ],
        prev,
        keyOf,
      ).map(keyOf),
    ).toEqual(["3"])
  })

  it("does not count a completely replaced list as unread tail additions", () => {
    const prev = captureTailSnapshot(
      [
        { id: "a", mine: false },
        { id: "b", mine: false },
      ],
      keyOf,
    )
    const next: Msg[] = [
      { id: "x", mine: false },
      { id: "y", mine: false },
      { id: "z", mine: false },
    ]
    expect(findTailAdded(next, prev, keyOf)).toEqual([])
  })

  it("returns initial items when transitioning from an empty list", () => {
    const prev = captureTailSnapshot<Msg>([], keyOf)
    const next: Msg[] = [{ id: "1", mine: false }]
    expect(findTailAdded(next, prev, keyOf).map(keyOf)).toEqual(["1"])
  })

  it("detects prepended items by object identity when getKey is omitted", () => {
    const m10: Msg = { id: "10", mine: false }
    const m11: Msg = { id: "11", mine: false }
    const prev = captureTailSnapshot([m10, m11])
    const older: Msg = { id: "9", mine: false }
    const newer: Msg = { id: "12", mine: false }

    expect(findTailAdded([older, m10, m11], prev)).toEqual([])
    expect(findTailAdded([older, m10, m11, newer], prev)).toEqual([newer])
  })

  it("falls back to length diff when getKey is omitted and references are recreated", () => {
    const prev = captureTailSnapshot([
      { id: "1", mine: false },
      { id: "2", mine: false },
    ])
    const next: Msg[] = [
      { id: "1", mine: false },
      { id: "2", mine: false },
      { id: "3", mine: false },
    ]
    expect(findTailAdded(next, prev).map(keyOf)).toEqual(["3"])
  })
})
