import { MantineProvider } from "@mantine/core"
import type { ReactNode } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { describe, expect, it } from "vitest"
import { type StickToBottom, useStickToBottom } from "./stick-to-bottom"

interface Msg {
  id: string
  mine: boolean
}

function Probe({ items }: { items: Msg[] }): ReactNode {
  const stick: StickToBottom = useStickToBottom({
    ready: true,
    items,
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
