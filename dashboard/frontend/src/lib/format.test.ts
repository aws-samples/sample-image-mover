import { describe, expect, it } from "vitest";
import {
  formatBytes,
  formatCount,
  formatPercent,
  formatRate,
  formatRelative,
} from "./format";

describe("formatBytes", () => {
  it("dashes nullish + non-finite", () => {
    expect(formatBytes(null)).toBe("—");
    expect(formatBytes(undefined)).toBe("—");
    expect(formatBytes(NaN)).toBe("—");
  });
  it("zero is 0 B", () => {
    expect(formatBytes(0)).toBe("0 B");
    expect(formatBytes(-5)).toBe("0 B");
  });
  it("scales through IEC units", () => {
    expect(formatBytes(512)).toBe("512 B");
    expect(formatBytes(1024)).toBe("1.00 KiB");
    expect(formatBytes(1024 * 1024)).toBe("1.00 MiB");
    expect(formatBytes(1.2 * 1024 ** 4)).toBe("1.20 TiB");
    expect(formatBytes(8.4 * 1024 ** 4)).toBe("8.40 TiB");
  });
  it("drops decimals at >= 100", () => {
    expect(formatBytes(150 * 1024)).toBe("150 KiB");
  });
});

describe("formatRate", () => {
  it("dashes nullish", () => {
    expect(formatRate(null)).toBe("—");
    expect(formatRate(undefined)).toBe("—");
  });
  it("0 j/s for zero (terminal runs)", () => {
    expect(formatRate(0)).toBe("0 j/s");
  });
  it("two decimals below 1", () => {
    expect(formatRate(0.42)).toBe("0.42 j/s");
  });
  it("one decimal between 1 and 100", () => {
    expect(formatRate(8.5)).toBe("8.5 j/s");
  });
  it("commas at large rates", () => {
    expect(formatRate(1402)).toBe("1,402 j/s");
  });
});

describe("formatRelative", () => {
  const NOW = new Date("2026-05-21T12:00:00Z");
  it("dashes invalid", () => {
    expect(formatRelative(null, NOW)).toBe("—");
    expect(formatRelative(undefined, NOW)).toBe("—");
    expect(formatRelative("not a date", NOW)).toBe("—");
  });
  it("seconds, minutes, hours, days", () => {
    expect(formatRelative("2026-05-21T11:59:30Z", NOW)).toBe("30s ago");
    expect(formatRelative("2026-05-21T11:55:00Z", NOW)).toBe("5m ago");
    expect(formatRelative("2026-05-21T09:00:00Z", NOW)).toBe("3h ago");
    expect(formatRelative("2026-05-19T12:00:00Z", NOW)).toBe("2d ago");
  });
  it("caps at 1y+", () => {
    expect(formatRelative("2024-01-01T00:00:00Z", NOW)).toBe("1y+ ago");
  });
});

describe("formatPercent", () => {
  it("nullish dashes", () => {
    expect(formatPercent(null)).toBe("—");
  });
  it("renders ratio as percent", () => {
    expect(formatPercent(0.998)).toBe("99.8%");
    expect(formatPercent(1)).toBe("100.0%");
    expect(formatPercent(0)).toBe("0.0%");
  });
});

describe("formatCount", () => {
  it("nullish dashes", () => {
    expect(formatCount(null)).toBe("—");
  });
  it("commas in thousands", () => {
    expect(formatCount(8200)).toBe("8,200");
    expect(formatCount(1_234_567)).toBe("1,234,567");
  });
});
