/*
 * Helpers for client-side construction of AWS S3 console deep-links
 * from the operator's raw `s3://<bucket>/<key>` URLs (PRD §6.3
 * header strip + §11.3).
 *
 * The dashboard pod has zero AWS credentials in v1; these helpers
 * never touch S3, they just transform a URL string.
 */

export interface S3Ref {
  bucket: string;
  key: string;
}

export function parseS3Url(url: string | null | undefined): S3Ref | null {
  if (!url) return null;
  const m = /^s3:\/\/([^\/]+)\/(.+)$/.exec(url.trim());
  if (!m) return null;
  return { bucket: m[1], key: m[2] };
}

/*
 * consoleUrl builds an AWS console deep-link to a single object.
 * When `region` is empty, falls back to the region-less host that
 * AWS auto-redirects to the right region (mild flicker on click,
 * but no broken link). Per PRD §6.3: "users authenticate to S3 via
 * whatever path their browser already has".
 */
export function consoleUrl(ref: S3Ref, region: string): string {
  const params = new URLSearchParams();
  if (region) params.set("region", region);
  params.set("prefix", ref.key);
  const host = region ? `${region}.console.aws.amazon.com` : `s3.console.aws.amazon.com`;
  return `https://${host}/s3/object/${ref.bucket}?${params}`;
}

/*
 * objectListUrl points at the *folder* containing the artifact —
 * useful for the failed-jobs panel which wants to surface both the
 * JSON and CSV siblings without picking a favorite.
 */
export function consoleFolderUrl(ref: S3Ref, region: string): string {
  // Strip the trailing filename to get the prefix.
  const slash = ref.key.lastIndexOf("/");
  const prefix = slash >= 0 ? ref.key.slice(0, slash + 1) : ref.key;
  const params = new URLSearchParams();
  if (region) params.set("region", region);
  params.set("prefix", prefix);
  const host = region ? `${region}.console.aws.amazon.com` : `s3.console.aws.amazon.com`;
  return `https://${host}/s3/buckets/${ref.bucket}?${params}`;
}
