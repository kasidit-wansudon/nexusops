"use client";

import { useState } from "react";
import { Empty, ErrorNote, Field, FormButton, Loaded, PageHeader, Row, Section, Select } from "@/components/shared";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useAction, useData, useSession } from "@/lib/session";
import type { ApiKey, Notifications, Project } from "@/lib/types";
import { formatDate } from "@/lib/utils";

const events: [keyof Omit<Notifications, "channels">, string][] = [
  ["deploy_success", "A deployment succeeded"],
  ["deploy_failure", "A deployment failed"],
  ["pipeline_success", "A pipeline succeeded"],
  ["pipeline_failure", "A pipeline failed"],
];

export default function SettingsPage() {
  const { client, can } = useSession();
  const keys = useData<ApiKey[]>("/api-keys");
  const projects = useData<Project[]>("/projects");
  const notifications = useData<Notifications>(can("project.read") ? "/notifications" : null);
  const [created, setCreated] = useState<ApiKey | null>(null);
  const [copied, setCopied] = useState(false);
  const [sent, setSent] = useState(false);
  const action = useAction();

  return (
    <>
      <PageHeader title="Settings" />
      <ErrorNote>{action.error}</ErrorNote>
      <Section
        title="Your API keys"
        action={
          <FormButton
            label="New key"
            title="New API key"
            description="For nexusctl and scripts. A key is valid for one year."
            submitLabel="Create"
            submit={async ({ name, project_id, scope }) => {
              const permissions = scope === "deploy" ? ["project.read", "pipeline.run", "deploy.create"] : [];
              setCreated(await client.post<ApiKey>("/api-keys", { name, project_id, permissions }));
              setCopied(false);
              keys.reload();
            }}
          >
            <Field label="Name">
              <Input name="name" required placeholder="laptop" />
            </Field>
            <Field label="Project">
              <Select name="project_id">
                <option value="">all projects</option>
                {projects.data?.map((p) => (
                  <option key={p.id}>{p.id}</option>
                ))}
              </Select>
            </Field>
            <Field label="May do">
              <Select name="scope">
                <option value="">everything you may do</option>
                <option value="deploy">read, run pipelines and deploy only</option>
              </Select>
            </Field>
          </FormButton>
        }
      >
        {created?.key && (
          <div className="mx-6 mb-4 rounded-lg border border-primary/30 bg-primary/10 p-4 text-sm" role="status">
            <p className="font-medium">Copy the key now, it is not shown again.</p>
            <p className="mt-2 break-all font-mono text-xs">{created.key}</p>
            <div className="mt-3 flex gap-2">
              <Button
                size="sm"
                onClick={() => {
                  void navigator.clipboard.writeText(created.key!).then(() => setCopied(true));
                }}
              >
                {copied ? "Copied" : "Copy"}
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setCreated(null)}>
                Done
              </Button>
            </div>
          </div>
        )}
        <Loaded from={keys}>
          {(list) =>
            list.length === 0 ? (
              <Empty>You have no API key.</Empty>
            ) : (
              list.map((k) => (
                <Row key={k.id}>
                  <div className="min-w-0 flex-1">
                    <p className="truncate text-sm font-medium">{k.name}</p>
                    <p className="text-xs text-muted-foreground">
                      {k.project_id || "all projects"}, {k.permissions?.length ? k.permissions.join(", ") : "all permissions"},
                      last used {formatDate(k.last_used_at)}, valid until {new Date(k.expires_at).toLocaleDateString()}
                    </p>
                  </div>
                  <FormButton
                    variant="ghost"
                    danger
                    label="Revoke"
                    title={`Revoke ${k.name}?`}
                    description="Whatever uses this key loses its access at once."
                    submitLabel="Revoke"
                    submit={async () => {
                      await client.request("DELETE", `/api-keys/${k.id}`);
                      keys.reload();
                    }}
                  />
                </Row>
              ))
            )
          }
        </Loaded>
      </Section>
      {can("project.read") && (
        <Section
          title="Notifications"
          action={
            can("settings.manage") &&
            !!notifications.data?.channels.length && (
              <Button
                size="sm"
                variant="outline"
                loading={action.busy}
                onClick={() => void action.run(() => client.post("/notifications/test")).then(setSent)}
              >
                {sent ? "Sent" : "Send a test"}
              </Button>
            )
          }
        >
          <Loaded from={notifications}>
            {(n) => (
              <>
                <p className="px-6 pb-4 text-sm text-muted-foreground">
                  {n.channels.length
                    ? `Sent to: ${n.channels.join(", ")}.`
                    : "No channel is set up. The server reads them from NEXUS_SLACK_WEBHOOK_URL, NEXUS_DISCORD_WEBHOOK_URL and NEXUS_NOTIFY_WEBHOOK_URL."}
                </p>
                {events.map(([key, label]) => (
                  <Row key={key}>
                    <label className="flex flex-1 items-center gap-3 text-sm">
                      <input
                        type="checkbox"
                        className="h-4 w-4 accent-nexus-green-500"
                        checked={n[key]}
                        disabled={!can("settings.manage")}
                        onChange={(e) => {
                          const next = { ...n, [key]: e.target.checked };
                          void action
                            .run(() => client.request("PUT", "/notifications", next))
                            .then(notifications.reload);
                        }}
                      />
                      {label}
                    </label>
                  </Row>
                ))}
              </>
            )}
          </Loaded>
        </Section>
      )}
    </>
  );
}
