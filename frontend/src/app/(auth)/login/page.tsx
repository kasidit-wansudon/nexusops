"use client";

import { Zap } from "lucide-react";
import { useRouter } from "next/navigation";
import { useEffect, useState, type FormEvent } from "react";
import { ErrorNote, Field } from "@/components/shared";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Client } from "@/lib/api";
import { useAction, useSession } from "@/lib/session";

const names: Record<string, string> = { github: "GitHub", gitlab: "GitLab" };

export default function LoginPage() {
  const { client, ready, signIn } = useSession();
  const router = useRouter();
  const action = useAction();
  const [providers, setProviders] = useState<string[]>([]);
  const [problem, setProblem] = useState<string | null>(null);

  // After the sign-in with a provider the server sends the browser back here with
  // the result behind the #.
  useEffect(() => {
    if (!ready) return;
    const result = new URLSearchParams(window.location.hash.slice(1));
    if (window.location.hash) window.history.replaceState(null, "", window.location.pathname);
    const token = result.get("token");
    // eslint-disable-next-line react-hooks/set-state-in-effect
    if (result.get("error")) setProblem(result.get("error"));
    if (token) signIn(token);
  }, [ready, signIn]);

  useEffect(() => {
    if (ready && client.token) router.replace("/");
  }, [ready, client, router]);

  useEffect(() => {
    if (!ready) return;
    client
      .fetch("/auth/providers")
      .then((r) => r.json())
      .then((r: { providers: string[] }) => setProviders(r.providers))
      .catch((reason: Error) => setProblem(reason.message));
  }, [ready, client]);

  const withKey = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const key = String(new FormData(e.currentTarget).get("key")).trim();
    setProblem(null);
    if (await action.run(() => new Client(client.url, key).get("/me"))) signIn(key);
  };

  return (
    <main className="flex min-h-screen items-center justify-center px-6 py-12">
      <div className="w-full max-w-sm space-y-8">
        <div className="flex items-center gap-3">
          <div className="flex h-10 w-10 items-center justify-center rounded-xl bg-primary">
            <Zap className="h-5 w-5 text-primary-foreground" />
          </div>
          <h1 className="text-2xl font-bold">NexusOps</h1>
        </div>
        <ErrorNote>{action.error || problem}</ErrorNote>
        {providers.length > 0 && (
          <div className="space-y-3">
            {providers.map((name) => (
              <a
                key={name}
                href={`${client.url}/auth/${name}`}
                className="flex h-10 items-center justify-center rounded-md border border-input text-sm font-medium hover:bg-accent"
              >
                Sign in with {names[name]}
              </a>
            ))}
          </div>
        )}
        <form onSubmit={withKey} className="space-y-4">
          <Field label="API key" hint="The server prints the admin key when it starts for the first time.">
            <Input name="key" type="password" autoComplete="off" required placeholder="nxo_..." />
          </Field>
          <Button type="submit" className="w-full" loading={action.busy}>
            Sign in
          </Button>
        </form>
      </div>
    </main>
  );
}
