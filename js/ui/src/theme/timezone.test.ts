import { describe, expect, it } from "vitest"
import { formatFileSize } from "./file-size"
import { formatTimeZoneLocal, formatTimeZoneOffset, listTimeZones, normalizeTimeZone } from "./timezone"

describe("formatFileSize and timezone helpers", () => {
  it("formats byte counts concisely", () => {
    expect(formatFileSize(0)).toBe("0 B")
    expect(formatFileSize(512)).toBe("512 B")
    expect(formatFileSize(1536)).toBe("1.5 KB")
    expect(formatFileSize(1024 * 1024)).toBe("1 MB")
  })

  it("normalizes legacy IANA names and computes offset & local clock", () => {
    expect(normalizeTimeZone("Asia/Calcutta")).toBe("Asia/Kolkata")
    expect(normalizeTimeZone("Asia/Shanghai")).toBe("Asia/Shanghai")
    expect(listTimeZones()).toContain("Asia/Kolkata")
    expect(formatTimeZoneOffset("Asia/Shanghai")).toBe("UTC+08:00")
    expect(formatTimeZoneLocal("UTC", new Date("2026-11-28T13:05:00Z"))).toBe("13:05")
    expect(formatTimeZoneLocal("Invalid/Zone")).toBe("")
  })
})
