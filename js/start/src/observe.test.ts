import { afterEach, describe, expect, it, vi } from "vitest"
import { createObserveBridge, type ObservableApp, type ObserveSink } from "./observe"

describe("observe bridge", () => {
  const origWindow = globalThis.window

  afterEach(() => {
    if (origWindow === undefined) {
      Reflect.deleteProperty(globalThis, "window")
    } else {
      globalThis.window = origWindow
    }
  })

  it("defers attachment until sink is enabled and syncs route & optional session", () => {
    globalThis.window = {} as Window & typeof globalThis
    const bridge = createObserveBridge()
    let onResolved: (() => void) | undefined
    let onSession: (() => void) | undefined
    let currentUser: { account: string; tenant?: string } | null = { account: "u1", tenant: "t1" }

    const app: ObservableApp = {
      router: {
        state: { matches: [{ routeId: "/_app/inbox" }] },
        subscribe(_event, listener) {
          onResolved = listener
        },
      },
      session: {
        identity: () => currentUser,
        subscribe(listener) {
          onSession = listener
        },
      },
    }

    const reportError = vi.fn()
    const setViewName = vi.fn()
    const setUser = vi.fn()
    const clearUser = vi.fn()
    const sink: ObserveSink = { reportError, setViewName, setUser, clearUser }

    bridge.bind(app)
    expect(setViewName).not.toHaveBeenCalled()

    bridge.enable(sink)
    expect(setViewName).toHaveBeenCalledWith("/_app/inbox")
    expect(setUser).toHaveBeenCalledWith("u1", "t1")

    currentUser = null
    onSession?.()
    expect(clearUser).toHaveBeenCalledTimes(1)

    onResolved?.()
    expect(setViewName).toHaveBeenCalledTimes(2)

    bridge.reportError(new Error("boom"), {
      routeId: "/_app/inbox",
      pathname: "/t/acme/inbox",
      error: {
        kind: "server",
        status: 500,
        code: "server.error",
        message: "boom",
        fields: [{ location: "body.name", message: "invalid" }],
        params: {},
        requestId: "req-1",
      },
    })
    expect(reportError).toHaveBeenCalledTimes(1)
  })

  it("cleans up previous router & session subscriptions on rebind and dispose", () => {
    globalThis.window = {} as Window & typeof globalThis
    const bridge = createObserveBridge()
    const unsubRoute = vi.fn()
    const unsubSession = vi.fn()
    const sink: ObserveSink = {
      reportError: vi.fn(),
      setViewName: vi.fn(),
      setUser: vi.fn(),
      clearUser: vi.fn(),
    }
    const app: ObservableApp = {
      router: {
        state: { matches: [{ routeId: "/" }] },
        subscribe: () => unsubRoute,
      },
      session: {
        identity: () => null,
        subscribe: () => ({ unsubscribe: unsubSession }),
      },
    }

    bridge.enable(sink)
    bridge.bind(app)
    bridge.bind(app)
    expect(unsubRoute).toHaveBeenCalledTimes(1)
    expect(unsubSession).toHaveBeenCalledTimes(1)

    bridge.dispose()
    expect(unsubRoute).toHaveBeenCalledTimes(2)
    expect(unsubSession).toHaveBeenCalledTimes(2)
  })
})
