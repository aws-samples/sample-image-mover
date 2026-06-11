import { describe, expect, it } from "vitest";
import { consoleFolderUrl, consoleUrl, parseS3Url } from "./s3";

describe("parseS3Url", () => {
  it("returns null for non-s3 URLs and nullish", () => {
    expect(parseS3Url(null)).toBeNull();
    expect(parseS3Url(undefined)).toBeNull();
    expect(parseS3Url("")).toBeNull();
    expect(parseS3Url("https://example.com/foo")).toBeNull();
    expect(parseS3Url("s3:/missing-slash/key")).toBeNull();
  });

  it("parses bucket + key", () => {
    expect(parseS3Url("s3://my-bucket/path/to/summary.json")).toEqual({
      bucket: "my-bucket",
      key: "path/to/summary.json",
    });
    // Trims surrounding whitespace because operator-written URLs
    // sometimes pick up trailing newlines from kubectl output.
    expect(parseS3Url("  s3://b/k  ")).toEqual({ bucket: "b", key: "k" });
  });
});

describe("consoleUrl", () => {
  it("builds a region-qualified URL", () => {
    const url = consoleUrl(
      { bucket: "platform-image-mover", key: "image-mover/run-1/summary.json" },
      "us-east-2",
    );
    expect(url).toBe(
      "https://us-east-2.console.aws.amazon.com/s3/object/platform-image-mover" +
        "?region=us-east-2&prefix=image-mover%2Frun-1%2Fsummary.json",
    );
  });

  it("falls back to region-less host when region is empty", () => {
    const url = consoleUrl({ bucket: "b", key: "k" }, "");
    expect(url).toBe("https://s3.console.aws.amazon.com/s3/object/b?prefix=k");
  });
});

describe("consoleFolderUrl", () => {
  it("strips filename to point at the prefix", () => {
    const url = consoleFolderUrl(
      { bucket: "b", key: "image-mover/run-1/summary.json" },
      "us-east-2",
    );
    expect(url).toContain("/s3/buckets/b");
    expect(url).toContain("prefix=image-mover%2Frun-1%2F");
  });
});
