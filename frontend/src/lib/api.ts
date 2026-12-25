export class ApiError extends Error {
  constructor(
    message: string,
    public status: number
  ) {
    super(message);
    this.name = "ApiError";
  }
}

const TOKEN = "nexusops_token";

export function loadToken(): string | null {
  return typeof window === "undefined" ? null : window.localStorage.getItem(TOKEN);
}

export function storeToken(token: string | null) {
  if (token) window.localStorage.setItem(TOKEN, token);
  else window.localStorage.removeItem(TOKEN);
}

async function problem(response: Response): Promise<ApiError> {
  let message = `The server answered with status ${response.status}`;
  try {
    const body = (await response.json()) as { error?: string };
    if (body.error) message = body.error.charAt(0).toUpperCase() + body.error.slice(1);
  } catch {
    // not JSON, for example the error page of a proxy
  }
  return new ApiError(message, response.status);
}

// Client talks to the API server.
export class Client {
  constructor(
    readonly url: string,
    readonly token: string | null,
    private readonly onSignedOut: () => void = () => {}
  ) {}

  async fetch(path: string, init: RequestInit = {}): Promise<Response> {
    let response: Response;
    try {
      response = await fetch(this.url + path, {
        ...init,
        headers: {
          ...(init.body ? { "Content-Type": "application/json" } : {}),
          ...(this.token ? { Authorization: `Bearer ${this.token}` } : {}),
        },
      });
    } catch (error) {
      if (error instanceof DOMException && error.name === "AbortError") throw error;
      throw new ApiError(`The server at ${this.url} does not answer`, 0);
    }
    if (response.ok) return response;
    if (response.status === 401 && this.token) this.onSignedOut();
    throw await problem(response);
  }

  async request<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
    const response = await this.fetch(`/api/v1${path}`, {
      method,
      body: body === undefined ? undefined : JSON.stringify(body),
      signal,
    });
    return (response.status === 204 ? undefined : await response.json()) as T;
  }

  get<T>(path: string, signal?: AbortSignal) {
    return this.request<T>("GET", path, undefined, signal);
  }

  post<T>(path: string, body?: unknown) {
    return this.request<T>("POST", path, body);
  }

  // stream reads server-sent events until the server ends them.
  async stream(
    path: string,
    onEvent: (event: string, data: unknown) => void,
    signal: AbortSignal
  ): Promise<void> {
    const response = await this.fetch(`/api/v1${path}`, { signal });
    const reader = response.body!.getReader();
    const decoder = new TextDecoder();
    let rest = "";
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return;
      rest += decoder.decode(value, { stream: true });
      const blocks = rest.split("\n\n");
      rest = blocks.pop() ?? "";
      for (const block of blocks) {
        let event = "";
        for (const line of block.split("\n")) {
          if (line.startsWith("event: ")) event = line.slice(7);
          if (line.startsWith("data: ")) onEvent(event, JSON.parse(line.slice(6)));
        }
      }
    }
  }
}
