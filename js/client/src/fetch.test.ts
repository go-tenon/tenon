import { describe, expect, it, vi } from "vitest"
import { HttpError, sleep } from "./fetch"

describe("HttpError", () => {
  it("无 detail 时回退到 title，再回退到 HTTP status", () => {
    expect(new HttpError(422, { title: "Unprocessable Entity" }).message).toBe("Unprocessable Entity")
    expect(new HttpError(422, { title: "Title", detail: "具体错误" }).message).toBe("具体错误")
    expect(new HttpError(500, undefined).message).toBe("HTTP 500")
  })
})

describe("sleep", () => {
  it("正常等待结束时移除 abort 监听", async () => {
    const add = vi.fn()
    const remove = vi.fn()
    await sleep(1, { aborted: false, addEventListener: add, removeEventListener: remove })
    expect(add).toHaveBeenCalledTimes(1)
    expect(remove).toHaveBeenCalledTimes(1)
  })
})
