import { createMemoryHistory, createRootRoute, createRoute, createRouter } from "@tanstack/react-router"
import { describe, expect, it } from "vitest"
import { leafKeyOf, paneRouter, type RouteSnapshot, storeNames, takeSnapshot } from "./router-proxy"

function buildTestRouter() {
  const root = createRootRoute()
  const users = createRoute({ getParentRoute: () => root, path: "/users", staticData: { title: "用户" } })
  const posts = createRoute({ getParentRoute: () => root, path: "/posts", staticData: { title: "文章" } })
  const routeTree = root.addChildren([users, posts])
  return createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: ["/users"] }),
  })
}

describe("paneRouter / takeSnapshot", () => {
  it("暴露 TanStack Router 必需的 router.stores 成员并冻结非激活标签快照", async () => {
    const router = buildTestRouter()
    await router.load()

    for (const name of storeNames) {
      expect(router.stores[name]).toBeDefined()
    }
    expect(typeof router.stores.getMatchStore).toBe("function")

    const usersKey = leafKeyOf(router.stores.matches.get() as never)
    expect(usersKey).toBe("/users")

    const usersSnapshot: RouteSnapshot | undefined = takeSnapshot(router)
    expect(usersSnapshot).toBeDefined()

    const proxiedUsers = paneRouter(router, usersKey, () => usersSnapshot)
    expect(proxiedUsers.stores.location.get().pathname).toBe("/users")

    // 跳转到 /posts 后，原 /users 标签处于隐藏态，应继续读取它的冻结快照而非真实路由状态。
    router.history.push("/posts")
    await router.load()
    expect(router.stores.location.get().pathname).toBe("/posts")
    expect(proxiedUsers.stores.location.get().pathname).toBe("/users")
    expect(proxiedUsers.stores.matches.get().some((m) => m.routeId === "/users")).toBe(true)
    expect(proxiedUsers.stores.getMatchStore("/users").get()?.routeId).toBe("/users")

    // 跳回 /users 后，重新读取真实路由状态。
    router.history.push("/users")
    await router.load()
    expect(proxiedUsers.stores.location.get().pathname).toBe("/users")
  })
})
