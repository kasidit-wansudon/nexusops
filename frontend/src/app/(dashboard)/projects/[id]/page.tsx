"use client";

import { ExternalLink, Play, Rocket } from "lucide-react";
import { useRouter } from "next/navigation";
import { use, useEffect, useState } from "react";
import { DeploymentList, RunList } from "@/components/lists";
import { Output } from "@/components/output";
import {
  Empty,
  EnvironmentBadge,
  ErrorNote,
  Field,
  FormButton,
  Loaded,
  PageHeader,
  RoleSelect,
  Row,
  Section,
  Select,
  StatusBadge,
  roles,
} from "@/components/shared";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { keepFollowing, notRunning, withVariables } from "@/lib/output";
import { useAction, useData, useSession } from "@/lib/session";
import type { Deployment, LogLine, Project, Run, Team, User, Variable } from "@/lib/types";
import { formatBytes, formatDate, webAddress } from "@/lib/utils";

export default function ProjectPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = use(params);
  const router = useRouter();
  const { client } = useSession();
  const path = `/projects/${encodeURIComponent(id)}`;
  const project = useData<Project>(path);
  const deployments = useData<Deployment[]>(`/deployments?project=${encodeURIComponent(id)}`);
  const runs = useData<Run[]>(`/pipelines?project=${encodeURIComponent(id)}`);

  return (
    <Loaded from={project}>
      {(p) => {
        const link = webAddress(p.repository);
        const active = deployments.data?.filter((d) => d.status === "active") ?? [];
        return (
          <>
            <PageHeader
              title={p.name}
              description={
                <>
                  {p.description && <p>{p.description}</p>}
                  <p className="break-all">
                    {link ? (
                      <a href={link} target="_blank" rel="noreferrer" className="hover:text-foreground hover:underline">
                        {p.repository}
                      </a>
                    ) : (
                      p.repository
                    )}{" "}
                    ({p.branch})
                  </p>
                </>
              }
            >
              <FormButton
                variant="outline"
                label={
                  <>
                    <Play className="mr-2 h-3.5 w-3.5" />
                    Run pipeline
                  </>
                }
                title="Run pipeline"
                description="Runs the pipeline in nexusops.yaml of the branch."
                submitLabel="Run"
                submit={async (fields) => {
                  const run = await client.post<Run>(`${path}/pipelines`, fields);
                  router.push(`/pipelines/${run.id}`);
                }}
              >
                <Field label="Branch">
                  <Input name="branch" required defaultValue={p.branch} />
                </Field>
              </FormButton>
              <DeployButton path={path} active={active} onDone={deployments.reload} />
            </PageHeader>

            <Tabs defaultValue="environments">
              <TabsList className="h-auto max-w-full flex-wrap justify-start">
                <TabsTrigger value="environments">Environments</TabsTrigger>
                <TabsTrigger value="history">History</TabsTrigger>
                <TabsTrigger value="pipelines">Pipelines</TabsTrigger>
                <TabsTrigger value="logs">Logs</TabsTrigger>
                <TabsTrigger value="variables">Variables</TabsTrigger>
                <TabsTrigger value="settings">Settings</TabsTrigger>
              </TabsList>
              <TabsContent value="environments" className="space-y-4">
                <Loaded from={deployments}>
                  {(list) => {
                    const waiting = notRunning(list);
                    return (
                      <>
                        {active.length + waiting.length === 0 && (
                          <Card>
                            <Empty>Nothing is running. Run the pipeline or deploy an image.</Empty>
                          </Card>
                        )}
                        {active.map((d) => (
                          <Environment key={d.environment} path={path} d={d} list={list} onDone={deployments.reload} />
                        ))}
                        {waiting.map((d) => (
                          <Card key={d.environment} className="space-y-2 p-5">
                            <p className="flex flex-wrap items-center gap-2 font-semibold">
                              <EnvironmentBadge name={d.environment} />v{d.version}
                              <StatusBadge status={d.status} />
                            </p>
                            <p className="break-all font-mono text-xs text-muted-foreground">{d.image}</p>
                            {d.error && <ErrorNote>Nothing is running here: {d.error}</ErrorNote>}
                          </Card>
                        ))}
                      </>
                    );
                  }}
                </Loaded>
              </TabsContent>
              <TabsContent value="history">
                <Section title="Deployments">
                  <Loaded from={deployments}>{(list) => <DeploymentList list={list} showProject={false} />}</Loaded>
                </Section>
              </TabsContent>
              <TabsContent value="pipelines">
                <Section title="Pipeline runs">
                  <Loaded from={runs}>{(list) => <RunList runs={list} showProject={false} />}</Loaded>
                </Section>
              </TabsContent>
              <TabsContent value="logs">
                <Logs path={path} environments={active.map((d) => d.environment)} />
              </TabsContent>
              <TabsContent value="variables">
                <Variables path={path} environments={withVariables(deployments.data ?? [])} />
              </TabsContent>
              <TabsContent value="settings" className="space-y-6">
                <Settings path={path} project={p} onDone={project.reload} />
              </TabsContent>
            </Tabs>
          </>
        );
      }}
    </Loaded>
  );
}

function DeployButton({ path, active, onDone }: { path: string; active: Deployment[]; onDone: () => void }) {
  const { client } = useSession();
  return (
    <FormButton
      label={
        <>
          <Rocket className="mr-2 h-3.5 w-3.5" />
          Deploy
        </>
      }
      title="Deploy an image"
      description="Port, health check and limits stay as they are in the running version. The first deployment of a new environment uses port 8080 and only checks that the port is open; use nexusctl or the pipeline for anything else."
      submitLabel="Deploy"
      submit={async ({ replicas, port, ...fields }) => {
        await client.post(`${path}/deploy`, {
          ...fields,
          ...(replicas ? { replicas: Number(replicas) } : {}),
          ...(port ? { port: Number(port) } : {}),
        });
        onDone();
      }}
    >
      <Field label="Image">
        <Input name="image" required placeholder="registry.example.com/shop:1.4" />
      </Field>
      <Field label="Environment">
        <Input name="environment" required defaultValue={active[0]?.environment ?? "production"} pattern="[a-z0-9\-]+" maxLength={20} />
      </Field>
      <div className="grid grid-cols-2 gap-4">
        <Field label="Replicas">
          <Input name="replicas" type="number" min={1} max={50} placeholder="unchanged" />
        </Field>
        <Field label="Port">
          <Input name="port" type="number" min={1} max={65535} placeholder="unchanged" />
        </Field>
      </div>
      <Field label="Strategy" hint="Canary needs the NexusOps proxy.">
        <Select name="strategy" defaultValue="">
          <option value="">unchanged</option>
          <option>rolling</option>
          <option>blue-green</option>
          <option>canary</option>
        </Select>
      </Field>
    </FormButton>
  );
}

function Environment({
  path,
  d,
  list,
  onDone,
}: {
  path: string;
  d: Deployment;
  list: Deployment[];
  onDone: () => void;
}) {
  const { client } = useSession();
  const environment = `${path}/environments/${encodeURIComponent(d.environment)}`;
  const newest = list.find((x) => x.environment === d.environment);
  const earlier = list.filter(
    (x) => x.environment === d.environment && x.id !== d.id && (x.status === "superseded" || x.status === "stopped")
  );
  const done = async (work: Promise<unknown>) => {
    await work;
    onDone();
  };
  return (
    <Card className="p-5">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <p className="flex flex-wrap items-center gap-2 font-semibold">
            <EnvironmentBadge name={d.environment} />v{d.version}
            <StatusBadge status={d.health.status} />
          </p>
          <p className="mt-1 break-all font-mono text-xs text-muted-foreground">{d.image}</p>
          {d.url && (
            <a
              href={d.url}
              target="_blank"
              rel="noreferrer"
              className="mt-1 inline-flex items-center gap-1 break-all text-sm text-primary hover:underline"
            >
              {d.url}
              <ExternalLink size={12} />
            </a>
          )}
        </div>
        <div className="flex flex-wrap gap-2">
          <FormButton
            variant="outline"
            label="Scale"
            title={`Scale ${d.environment}`}
            submitLabel="Scale"
            submit={({ replicas }) => done(client.post(`${environment}/scale`, { replicas: Number(replicas) }))}
          >
            <Field label="Replicas">
              <Input name="replicas" type="number" min={1} max={50} required defaultValue={d.spec.replicas} />
            </Field>
          </FormButton>
          <FormButton
            variant="outline"
            label="Promote"
            title={`Promote ${d.environment}`}
            description="Deploys the same image to another environment."
            submitLabel="Promote"
            submit={({ to }) => done(client.post(`${path}/promote`, { from: d.environment, to }))}
          >
            <Field label="To environment">
              <Input name="to" required defaultValue={d.environment === "production" ? "" : "production"} />
            </Field>
          </FormButton>
          {earlier.length > 0 && (
            <FormButton
              variant="outline"
              label="Roll back"
              title={`Roll back ${d.environment}`}
              description="Deploys the image and settings of an earlier version again, with the variables of today."
              submitLabel="Roll back"
              submit={({ version }) =>
                done(client.post(`${path}/rollback`, { environment: d.environment, version: Number(version) }))
              }
            >
              <Field label="Version">
                <Select name="version">
                  {earlier.map((x) => (
                    <option key={x.id} value={x.version}>
                      v{x.version} {x.image} ({formatDate(x.started_at)})
                    </option>
                  ))}
                </Select>
              </Field>
            </FormButton>
          )}
          <FormButton
            variant="outline"
            danger
            label="Stop"
            title={`Stop ${d.environment}?`}
            description="The containers are removed and the service is not reachable any more. The history stays."
            submitLabel="Stop"
            submit={() => done(client.request("DELETE", environment))}
          />
        </div>
      </div>
      <dl className="mt-4 grid grid-cols-2 gap-4 text-sm sm:grid-cols-4">
        {[
          ["Ready", `${d.health.ready} of ${d.spec.replicas}`],
          ["CPU", `${d.health.cpu.toFixed(2)} cores`],
          ["Memory", formatBytes(d.health.memory)],
          ["Deployed", formatDate(d.finished_at)],
        ].map(([name, value]) => (
          <div key={name}>
            <dt className="text-xs text-muted-foreground">{name}</dt>
            <dd className="font-medium">{value}</dd>
          </div>
        ))}
      </dl>
      {d.expires_at && (
        <p className="mt-3 text-xs text-muted-foreground">
          Preview, removed on {new Date(d.expires_at).toLocaleString()} or when the pull request is closed.
        </p>
      )}
      <div className="mt-4 space-y-2 empty:hidden">
        {d.error && <ErrorNote>{d.error}</ErrorNote>}
        {d.health.message && <ErrorNote>{d.health.message}</ErrorNote>}
        {newest && newest.status === "deploying" && (
          <p className="text-sm text-nexus-blue-400">
            v{newest.version} is being deployed ({newest.spec.strategy}).
          </p>
        )}
        {newest && newest.status === "failed" && newest.version > d.version && (
          <ErrorNote>
            v{newest.version} failed, v{d.version} goes on: {newest.error}
          </ErrorNote>
        )}
      </div>
    </Card>
  );
}

function EnvironmentPicker({
  value,
  onChange,
  options,
}: {
  value: string;
  onChange: (value: string) => void;
  options: string[];
}) {
  return (
    <Select aria-label="Environment" value={value} onChange={(e) => onChange(e.target.value)} className="w-40">
      {options.map((name) => (
        <option key={name}>{name}</option>
      ))}
    </Select>
  );
}

function Logs({ path, environments }: { path: string; environments: string[] }) {
  const { client } = useSession();
  const [chosen, setChosen] = useState("");
  const environment = chosen || environments[0] || "production";
  const [level, setLevel] = useState("");
  const [state, setState] = useState<{ lines: LogLine[]; error: string | null }>({ lines: [], error: null });

  useEffect(() => {
    const abort = new AbortController();
    const query = new URLSearchParams({ environment, tail: "500", ...(level ? { level } : {}) });
    void keepFollowing<LogLine>(
      client,
      { last: `${path}/logs?${query}`, live: `${path}/logs/stream?${query}` },
      {
        lines: (lines) => setState({ lines, error: null }),
        line: (line) => setState((old) => ({ ...old, lines: [...old.lines.slice(-1999), line] })),
        error: (error) => setState((old) => ({ ...old, error })),
      },
      abort.signal
    );
    return () => abort.abort();
  }, [client, path, environment, level]);

  return (
    <Section
      title="Output of the service"
      action={
        <div className="flex gap-2">
          <EnvironmentPicker
            value={environment}
            onChange={setChosen}
            options={environments.length ? environments : ["production"]}
          />
          <Select aria-label="Level" value={level} onChange={(e) => setLevel(e.target.value)} className="w-28">
            <option value="">all</option>
            {["error", "warn", "info", "debug"].map((l) => (
              <option key={l}>{l}</option>
            ))}
          </Select>
        </div>
      }
    >
      <ErrorNote>{state.error}</ErrorNote>
      <Output
        empty="No output yet. The server keeps the last lines in memory only."
        lines={state.lines.map((l) => ({
          prefix: new Date(l.timestamp).toLocaleTimeString(),
          text: l.message,
          tone: l.level === "error" || l.level === "warn" ? l.level : l.level === "debug" ? "dim" : undefined,
        }))}
      />
    </Section>
  );
}

function Variables({ path, environments }: { path: string; environments: string[] }) {
  const { client } = useSession();
  const [environment, setEnvironment] = useState(environments[0] ?? "production");
  const options = [...new Set(["production", ...environments, "build", environment])];
  const query = `?environment=${encodeURIComponent(environment)}`;
  const vars = useData<Variable[]>(`${path}/env${query}`);
  return (
    <Section
      title="Variables"
      action={
        <div className="flex flex-wrap items-center justify-end gap-2">
          <EnvironmentPicker value={environment} onChange={setEnvironment} options={options} />
          <FormButton
            variant="outline"
            label="Other"
            title="Another environment"
            description="Shows its variables. It does not have to exist: set the variables before the first deployment."
            submitLabel="Show"
            submit={async ({ name }) => setEnvironment(name)}
          >
            <Field label="Name">
              <Input name="name" required pattern="[a-z0-9]([a-z0-9\-]*[a-z0-9])?" maxLength={20} placeholder="staging" />
            </Field>
          </FormButton>
          <FormButton
            label="Set"
            title={`Set a variable of ${environment}`}
            description={
              environment === "build"
                ? "Pipelines get this variable."
                : "Containers get this variable at the next deployment."
            }
            submitLabel="Save"
            submit={async ({ name, value }) => {
              await client.request("PUT", `${path}/env`, { environment, variables: { [name]: value } });
              vars.reload();
            }}
          >
            <Field label="Name">
              <Input name="name" required pattern="[A-Za-z_][A-Za-z0-9_]*" autoComplete="off" />
            </Field>
            <Field label="Value" hint="Stored encrypted and shown masked.">
              <Input name="value" type="password" autoComplete="new-password" />
            </Field>
          </FormButton>
        </div>
      }
    >
      <Loaded from={vars}>
        {(list) =>
          list.length === 0 ? (
            <Empty>No variables in {environment}.</Empty>
          ) : (
            list.map((v) => (
              <Row key={v.key}>
                <span className="min-w-0 flex-1 break-all font-mono text-sm">{v.key}</span>
                <span className="font-mono text-sm text-muted-foreground">{v.value}</span>
                <span className="text-xs text-muted-foreground">{formatDate(v.updated_at)}</span>
                <FormButton
                  variant="ghost"
                  danger
                  label="Delete"
                  title={`Delete ${v.key}?`}
                  description={`It is removed from ${environment}. Running containers keep it until the next deployment.`}
                  submitLabel="Delete"
                  submit={async () => {
                    await client.request("DELETE", `${path}/env/${encodeURIComponent(v.key)}${query}`);
                    vars.reload();
                  }}
                />
              </Row>
            ))
          )
        }
      </Loaded>
    </Section>
  );
}

function Settings({ path, project, onDone }: { path: string; project: Project; onDone: () => void }) {
  const { client, can } = useSession();
  const router = useRouter();
  const action = useAction();
  const users = useData<User[]>(can("project.read") ? "/users" : null);
  const teams = useData<Team[]>("/teams");
  const change = (work: () => Promise<unknown>) => action.run(work).then((ok) => ok && onDone());
  const members = Object.entries(project.members ?? {});
  const others = users.data?.filter((u) => !project.members?.[u.id]) ?? [];

  return (
    <>
      <ErrorNote>{action.error}</ErrorNote>
      <Section title="General">
        <form
          className="space-y-4 p-6 pt-0"
          onSubmit={(e) => {
            e.preventDefault();
            const fields = Object.fromEntries(new FormData(e.currentTarget));
            void change(() => client.request("PATCH", path, fields));
          }}
        >
          <Field label="Description">
            <Input name="description" defaultValue={project.description} />
          </Field>
          <Field label="Repository">
            <Input name="repository" required defaultValue={project.repository} />
          </Field>
          <Field label="Branch">
            <Input name="branch" required defaultValue={project.branch} />
          </Field>
          <Button type="submit" size="sm" loading={action.busy}>
            Save
          </Button>
        </form>
      </Section>
      <Section
        title="Access"
        action={
          others.length > 0 && (
            <FormButton
              label="Add"
              title="Give access to this project"
              description="The role counts for this project only, on top of the role on the platform."
              submitLabel="Add"
              submit={async ({ user, role }) => {
                await client.request("PUT", `${path}/members/${encodeURIComponent(user)}`, { role });
                onDone();
              }}
            >
              <Field label="User">
                <Select name="user">
                  {others.map((u) => (
                    <option key={u.id}>{u.id}</option>
                  ))}
                </Select>
              </Field>
              <Field label="Role">
                <Select name="role" defaultValue="developer">
                  {roles.map((role) => (
                    <option key={role}>{role}</option>
                  ))}
                </Select>
              </Field>
            </FormButton>
          )
        }
      >
        <Row>
          <span className="text-sm">Team</span>
          <Select
            aria-label="Team"
            className="w-48"
            value={project.team_id}
            onChange={(e) => {
              const team_id = e.target.value;
              void change(() => client.request("PATCH", path, { team_id }));
            }}
          >
            <option value="">none</option>
            {teams.data?.map((t) => (
              <option key={t.id} value={t.id}>
                {t.name}
              </option>
            ))}
          </Select>
        </Row>
        {members.map(([user, role]) => (
          <Row key={user}>
            <span className="min-w-0 flex-1 break-all text-sm">{user}</span>
            <RoleSelect
              label={`Role of ${user}`}
              value={role}
              onChange={(next) =>
                void change(() => client.request("PUT", `${path}/members/${encodeURIComponent(user)}`, { role: next }))
              }
            />
            <Button
              variant="ghost"
              size="sm"
              onClick={() => void change(() => client.request("DELETE", `${path}/members/${encodeURIComponent(user)}`))}
            >
              Remove
            </Button>
          </Row>
        ))}
      </Section>
      <Section title="Delete the project">
        <Row>
          <p className="min-w-0 flex-1 text-sm text-muted-foreground">
            Stops all environments and deletes the variables and the history. The repository is not touched.
          </p>
          <FormButton
            variant="destructive"
            danger
            label="Delete"
            title={`Delete ${project.name}?`}
            description="This cannot be undone."
            submitLabel="Delete"
            submit={async ({ name }) => {
              if (name !== project.name) throw new Error("The name does not match.");
              await client.request("DELETE", path);
              router.push("/projects");
            }}
          >
            <Field label={`Type ${project.name} to confirm`}>
              <Input name="name" required autoComplete="off" />
            </Field>
          </FormButton>
        </Row>
      </Section>
    </>
  );
}
