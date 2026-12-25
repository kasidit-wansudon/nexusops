"use client";

import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { Client, loadToken, storeToken } from "./api";
import type { Me } from "./types";

interface Session {
  client: Client;
  ready: boolean; // the saved token has been read
  me: Me | null;
  error: string | null;
  signIn: (token: string) => void;
  signOut: () => void;
  can: (permission: string) => boolean;
  // subscribe calls back when the server reports a change.
  subscribe: (callback: () => void) => () => void;
}

const Context = createContext<Session | null>(null);

export function useSession(): Session {
  const session = useContext(Context);
  if (!session) throw new Error("useSession needs a SessionProvider");
  return session;
}

export function SessionProvider({ apiUrl, children }: { apiUrl: string; children: ReactNode }) {
  const [token, setToken] = useState<string | null>(null);
  const [ready, setReady] = useState(false);
  const [me, setMe] = useState<Me | null>(null);
  const [error, setError] = useState<string | null>(null);
  const listeners = useRef(new Set<() => void>());

  useEffect(() => {
    // The token only exists in the browser, so it is read after the first render.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setToken(loadToken());
    setReady(true);
  }, []);

  const forget = useCallback(() => {
    storeToken(null);
    setToken(null);
    setMe(null);
  }, []);

  const client = useMemo(() => new Client(apiUrl, token, forget), [apiUrl, token, forget]);

  useEffect(() => {
    if (!token) return;
    const abort = new AbortController();
    client
      .get<Me>("/me", abort.signal)
      .then((value) => {
        setMe(value);
        setError(null);
      })
      .catch((reason: Error) => {
        if (reason.name !== "AbortError") setError(reason.message);
      });
    return () => abort.abort();
  }, [client, token]);

  // The live connection only says that something has changed.
  useEffect(() => {
    if (!token) return;
    let socket: WebSocket | null = null;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let pause = 1000;
    let closed = false;
    const connect = () => {
      socket = new WebSocket(`${apiUrl.replace(/^http/, "ws")}/ws`, ["nexusops", token]);
      socket.onopen = () => {
        pause = 1000;
        socket?.send(JSON.stringify({ action: "join", room: "all" }));
      };
      socket.onmessage = () => listeners.current.forEach((callback) => callback());
      socket.onclose = () => {
        if (closed) return;
        timer = setTimeout(connect, pause);
        pause = Math.min(pause * 2, 60000);
      };
    };
    connect();
    return () => {
      closed = true;
      clearTimeout(timer);
      socket?.close();
    };
  }, [apiUrl, token]);

  const session = useMemo<Session>(
    () => ({
      client,
      ready,
      me,
      error,
      signIn: (value) => {
        storeToken(value);
        setError(null);
        setToken(value);
      },
      signOut: () => {
        client.post("/logout").catch(() => {});
        forget();
      },
      can: (permission) => me?.permissions.includes(permission) ?? false,
      subscribe: (callback) => {
        listeners.current.add(callback);
        return () => listeners.current.delete(callback);
      },
    }),
    [client, ready, me, error, forget]
  );

  return <Context.Provider value={session}>{children}</Context.Provider>;
}

export interface Data<T> {
  data: T | undefined;
  error: string | null;
  reload: () => void;
}

// useData loads an address of the API and keeps it up to date: after every
// change the server reports, and every 15 seconds for what it does not report.
// A path of null loads nothing.
export function useData<T>(path: string | null): Data<T> {
  const { client, subscribe } = useSession();
  const [state, setState] = useState<{ path: string | null; data?: T; error: string | null }>({
    path: null,
    error: null,
  });
  const [round, setRound] = useState(0);
  const reload = useCallback(() => setRound((n) => n + 1), []);

  useEffect(() => {
    if (path === null || !client.token) return;
    const abort = new AbortController();
    client
      .get<T>(path, abort.signal)
      .then((data) => setState({ path, data, error: null }))
      .catch((reason: Error) => {
        if (reason.name === "AbortError") return;
        // What is on screen stays there when a later request fails.
        setState((old) => ({
          path,
          data: old.path === path ? old.data : undefined,
          error: reason.message,
        }));
      });
    return () => abort.abort();
  }, [client, path, round]);

  useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | undefined;
    const stop = subscribe(() => {
      clearTimeout(timer); // many changes at once need one request only
      timer = setTimeout(reload, 200);
    });
    const interval = setInterval(() => {
      if (!document.hidden) reload();
    }, 15000);
    return () => {
      stop();
      clearTimeout(timer);
      clearInterval(interval);
    };
  }, [subscribe, reload]);

  const current = state.path === path;
  return { data: current ? state.data : undefined, error: current ? state.error : null, reload };
}

// useAction runs a request that changes something and keeps its error.
export function useAction() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const run = useCallback(async (work: () => Promise<unknown>): Promise<boolean> => {
    setBusy(true);
    setError(null);
    try {
      await work();
      return true;
    } catch (reason) {
      setError((reason as Error).message);
      return false;
    } finally {
      setBusy(false);
    }
  }, []);
  return { busy, error, run, clear: () => setError(null) };
}
