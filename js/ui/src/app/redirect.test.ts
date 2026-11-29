import { createSession } from "@go-tenon/client"
import { createMemoryHistory, createRootRoute, createRoute, isRedirect } from "@tanstack/react-router"
import { describe, expect, it } from "vitest"
import { createApp, redirectIfSignedIn } from "./app"
import { loginSearch, loginUrl, safeRedirect } from "./redirect"

describe("redirect & loginSearch", () => {
  it("safeRedirect 只接受同源相对路径", () => {
    expect(safeRedirect("/demo/inbox?tab=1#top")).toBe("/demo/inbox?tab=1#top")
    expect(safeRedirect("//evil.com/x", "/home")).toBe("/home")
    expect(safeRedirect("https://evil.com/x", "/home")).toBe("/home")
    expect(safeRedirect("/\\evil.com", "/home")).toBe("/home")
  })

  it("loginSearch 解析 redirect 和 switch", () => {
    expect(loginSearch({ redirect: "/demo/" })).toEqual({ redirect: "/demo/" })
    expect(loginSearch({ redirect: "/demo/", switch: "1" })).toEqual({ redirect: "/demo/", switch: true })
    expect(loginSearch({ switch: true })).toEqual({ redirect: undefined, switch: true })
    expect(loginSearch({ switch: "0" })).toEqual({ redirect: undefined })
  })

  it("loginUrl 构造登录页链接", () => {
    expect(loginUrl("/login")).toBe("/login")
    expect(loginUrl("/login", { redirect: "/demo/" })).toBe("/login?redirect=%2Fdemo%2F")
    expect(loginUrl("/login", { redirect: "/demo/", switchAccount: true })).toBe("/login?redirect=%2Fdemo%2F&switch=1")
  })

  it("redirectIfSignedIn：已登录无 switch 时重定向，带 switch 时放行，未登录放行", async () => {
    const signedInSession = createSession({ load: async () => ({ account: "u1" }) })
    const root = createRootRoute()
    const index = createRoute({ getParentRoute: () => root, path: "/" })
    const app = createApp({
      id: "redirect-if-signed-in",
      routeTree: root.addChildren([index]),
      session: signedInSession,
      homePath: "/workspaces",
      router: { history: createMemoryHistory({ initialEntries: ["/"] }) },
    })

    // 已登录且未带 switch：按 redirect 跳转。
    let caught: unknown
    try {
      await redirectIfSignedIn({ context: { app }, search: { redirect: "/demo/" } })
    } catch (err) {
      caught = err
    }
    expect(isRedirect(caught)).toBe(true)
    expect((caught as { options?: { href?: string } }).options?.href).toBe("/demo/")

    // 已登录且带 switch=true：停留在登录页不重定向。
    await expect(
      redirectIfSignedIn({ context: { app }, search: { redirect: "/demo/", switch: true } }),
    ).resolves.toBeUndefined()

    // 未登录：停留在登录页。
    signedInSession.signOut()
    await expect(redirectIfSignedIn({ context: { app }, search: { redirect: "/demo/" } })).resolves.toBeUndefined()

    app.dispose()
  })
})
