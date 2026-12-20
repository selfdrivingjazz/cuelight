import { createApiClient, type ApiClient, type components } from "@cuelight/api-client";

export const libraryEditor = import.meta.env.MODE === "editor";
export const controllerBaseUrl = libraryEditor ? "/control/api/v1" : import.meta.env.VITE_CONTROLLER_API_URL ?? (typeof window === "undefined" ? "http://localhost/api/v1" : "/api/v1");

// randomUUID is unavailable over HTTP; getRandomValues works on a LAN origin.
export function mutationKey(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

export const controllerFetch: typeof fetch = async (input, init) => {
  const response = await fetch(input, libraryEditor ? { ...init, credentials: "omit", redirect: "error", cache: "no-store" } : init);
  if (libraryEditor && response.status === 401) window.dispatchEvent(new Event("editor-sign-out"));
  return response;
};
let currentToken: string | undefined;

export let api: ApiClient = createApiClient({ baseUrl: controllerBaseUrl });

export function setApiToken(token: string | undefined): ApiClient {
  currentToken = token;
  api = createApiClient({ baseUrl: controllerBaseUrl, token, fetch: controllerFetch });
  return api;
}

export function getApiToken(): string | undefined { return currentToken; }
export async function getControllerHealth(): Promise<components["schemas"]["Health"]> {
  const response = await fetch("/health", { credentials: "omit", cache: "no-store" });
  if (!response.ok) throw new ApiRequestError(response.status, "Controller health is unavailable.");
  return await response.json() as components["schemas"]["Health"];
}


export class ApiRequestError extends Error {
  constructor(public readonly status: number | undefined, message: string) {
    super(message);
    this.name = "ApiRequestError";
  }
}

export function readApiResult<T extends { data?: unknown; error?: unknown; response?: Response }>(result: T): NonNullable<T["data"]> {
  if (result.error || !result.data) {
    const problem = result.error as { detail?: string; title?: string } | undefined;
    throw new ApiRequestError(result.response?.status, problem?.detail || problem?.title || "The controller returned an unexpected response.");
  }
  return result.data as NonNullable<T["data"]>;
}

/** For 204 responses: throws the problem detail (or `fallback`) unless the request succeeded. */
export function expectApiSuccess(result: { error?: unknown; response: Response }, fallback: string): void {
  if (result.response.ok && !result.error) return;
  const problem = result.error as { detail?: string; title?: string } | undefined;
  throw new ApiRequestError(result.response.status, problem?.detail || problem?.title || fallback);
}

export function hasCapability(operator: components["schemas"]["OperatorMe"], capability: string, scope: string): boolean {
  return operator.capabilities[capability] === true || operator.scopes.includes(scope) || operator.scopes.includes("admin");
}
