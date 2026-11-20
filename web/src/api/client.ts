import createClient from "openapi-fetch";
import type { components, paths } from "./schema";
export type Model<K extends keyof components["schemas"]> =
  components["schemas"][K];
let token = "";
export function setToken(value: string) {
  token = value;
}
export class APIError extends Error {
  constructor(
    public status: number,
    public problem: {
      detail?: string;
      title?: string;
      errors?: { location?: string; message?: string }[];
    },
  ) {
    super(problem.detail || problem.title || "请求失败，请检查连接后重试");
  }
}
export async function authenticatedFetch(
  input: RequestInfo | URL,
  init?: RequestInit,
) {
  const request = new Request(input, init);
  const sentToken = token;
  const path=new URL(request.url).pathname;
  const timeout=/^\/api\/v2\/(preparations(?:\/preview)?$|harbor\/members$|assessments$|experiments\/[^/]+\/assessment-preview$)/.test(path)?160000:15000;
  request.headers.set("Authorization", `Bearer ${sentToken}`);
  const response = await fetch(request, {
    signal: AbortSignal.any([request.signal, AbortSignal.timeout(timeout)]),
    redirect: "error",
  });
  if (response.status === 401 && sentToken === token) {
    token = "";
    window.dispatchEvent(new Event("acp:unauthorized"));
  }
  return response;
}
export const api = createClient<paths>({ fetch: authenticatedFetch });
export async function result<T>(
  promise: Promise<{ data?: T; error?: unknown; response: Response }>,
): Promise<T> {
  const value = await promise;
  if (!value.response.ok)
    throw new APIError(
      value.response.status,
      (value.error || {}) as APIError["problem"],
    );
  return value.data as T;
}
// Downloads use the same authenticated transport. No token is put into a URL.
export async function download(path: string, name: string) {
  if (
    !/^\/api\/v2\/(artifacts\/[0-9a-f-]+|bad-cases\/[0-9a-f-]+\/export|assessments\/[0-9a-f-]+\/report)(\?|$)/.test(
      path,
    )
  )
    throw new Error("不支持的下载地址");
  const response = await authenticatedFetch(path);
  if (!response.ok) throw new APIError(response.status, await response.json());
  const url = URL.createObjectURL(await response.blob());
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}
export const terminal = (state?: string) =>
  !!state && ["succeeded", "failed", "timed_out", "cancelled"].includes(state);
export const poll = (errors: number) => Math.min(30000, 2000 * 2 ** errors);
