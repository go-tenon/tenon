import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { checkNewVersion, watchVersion } from "./version"

/** 构造最小事件目标，记录和派发 document / window 上的事件。 */
function createEventBus() {
  const listeners = new Map<string, Set<() => void>>()
  return {
    addEventListener(type: string, fn: () => void) {
      let set = listeners.get(type)
      if (!set) {
        set = new Set()
        listeners.set(type, set)
      }
      set.add(fn)
    },
    removeEventListener(type: string, fn: () => void) {
      listeners.get(type)?.delete(fn)
    },
    emit(type: string) {
      for (const fn of [...(listeners.get(type) ?? [])]) fn()
    },
    count(type: string) {
      return listeners.get(type)?.size ?? 0
    },
  }
}

/** 排空当前微任务队列，确保异步 fetch 与 finally 清理均已执行完毕。 */
async function flushMicrotasks() {
  for (let i = 0; i < 4; i++) await Promise.resolve()
}

describe("watchVersion & checkNewVersion", () => {
  const origDocument = globalThis.document
  const origWindow = globalThis.window
  let docBus: ReturnType<typeof createEventBus>
  let winBus: ReturnType<typeof createEventBus>
  let visibilityState: DocumentVisibilityState

  beforeEach(() => {
    vi.useFakeTimers()
    docBus = createEventBus()
    winBus = createEventBus()
    visibilityState = "visible"
    globalThis.document = {
      get visibilityState() {
        return visibilityState
      },
      addEventListener: docBus.addEventListener,
      removeEventListener: docBus.removeEventListener,
    } as unknown as Document
    globalThis.window = {
      addEventListener: winBus.addEventListener,
      removeEventListener: winBus.removeEventListener,
    } as unknown as Window & typeof globalThis
  })

  afterEach(() => {
    vi.useRealTimers()
    if (origDocument === undefined) {
      Reflect.deleteProperty(globalThis, "document")
    } else {
      globalThis.document = origDocument
    }
    if (origWindow === undefined) {
      Reflect.deleteProperty(globalThis, "window")
    } else {
      globalThis.window = origWindow
    }
  })

  it("checkNewVersion 立即触发活跃监听器检查，发现新版本后通知一次并停止监听", async () => {
    let remote = "v1"
    const fetchMock = vi.fn(
      async () =>
        ({
          ok: true,
          json: async () => ({ version: remote }),
        }) as unknown as Response,
    )
    const onNewVersion = vi.fn()

    const stop = watchVersion({
      current: "v1",
      url: "/app/version.json",
      interval: 60_000,
      fetch: fetchMock as unknown as typeof fetch,
      onNewVersion,
    })

    // 挂载立即检查一次，版本一致不通知。
    await flushMicrotasks()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(onNewVersion).not.toHaveBeenCalled()

    // 服务端发版后，未到 60 秒轮询周期，调用 checkNewVersion 立刻检出新版本。
    remote = "v2"
    checkNewVersion()
    await flushMicrotasks()
    expect(onNewVersion).toHaveBeenCalledWith("v2")
    expect(fetchMock).toHaveBeenCalledTimes(2)

    // 检出新版本后自动清理全部事件监听并停止后续检查。
    expect(docBus.count("visibilitychange")).toBe(0)
    expect(winBus.count("online")).toBe(0)
    expect(winBus.count("vite:preloadError")).toBe(0)
    checkNewVersion()
    await vi.advanceTimersByTimeAsync(120_000)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    stop()
  })

  it("online 与 vite:preloadError 事件会立刻触发版本检查，stop 后清理监听器", async () => {
    let remote = "v1"
    const fetchMock = vi.fn(
      async () =>
        ({
          ok: true,
          json: async () => ({ version: remote }),
        }) as unknown as Response,
    )
    const onNewVersion = vi.fn()

    const stop = watchVersion({
      current: "v1",
      url: "/app/version.json",
      interval: 60_000,
      fetch: fetchMock as unknown as typeof fetch,
      onNewVersion,
    })

    await flushMicrotasks()
    expect(fetchMock).toHaveBeenCalledTimes(1)

    winBus.emit("online")
    await flushMicrotasks()
    expect(fetchMock).toHaveBeenCalledTimes(2)

    remote = "v2"
    winBus.emit("vite:preloadError")
    await flushMicrotasks()
    expect(onNewVersion).toHaveBeenCalledWith("v2")
    expect(fetchMock).toHaveBeenCalledTimes(3)

    stop()
    expect(winBus.count("online")).toBe(0)
    expect(winBus.count("vite:preloadError")).toBe(0)
  })

  it("页面处于后台时不发请求，切回前台立即检查", async () => {
    visibilityState = "hidden"
    const fetchMock = vi.fn(
      async () =>
        ({
          ok: true,
          json: async () => ({ version: "v2" }),
        }) as unknown as Response,
    )
    const onNewVersion = vi.fn()

    const stop = watchVersion({
      current: "v1",
      url: "/app/version.json",
      fetch: fetchMock as unknown as typeof fetch,
      onNewVersion,
    })

    checkNewVersion()
    winBus.emit("online")
    expect(fetchMock).not.toHaveBeenCalled()

    visibilityState = "visible"
    docBus.emit("visibilitychange")
    await flushMicrotasks()
    expect(onNewVersion).toHaveBeenCalledWith("v2")
    stop()
  })
})
