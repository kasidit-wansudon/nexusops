"use client";

import { CheckCircle2, Circle, Download, Loader2, MinusCircle, XCircle } from "lucide-react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import { use, useEffect, useState } from "react";
import { Output } from "@/components/output";
import { Empty, ErrorNote, Loaded, PageHeader, Row, Section, StatusBadge } from "@/components/shared";
import { Button } from "@/components/ui/button";
import { gather } from "@/lib/output";
import { useAction, useData, useSession } from "@/lib/session";
import type { Artifact, Run, RunLine, RunStatus } from "@/lib/types";
import { between, cn, formatBytes, formatDate, formatDuration, shortHash } from "@/lib/utils";

function StepIcon({ status }: { status: RunStatus }) {
  switch (status) {
    case "success":
      return <CheckCircle2 size={16} className="text-nexus-green-400" />;
    case "running":
      return <Loader2 size={16} className="animate-spin text-nexus-blue-400" />;
    case "failed":
      return <XCircle size={16} className="text-nexus-red-400" />;
    case "skipped":
    case "cancelled":
      return <MinusCircle size={16} className="text-muted-foreground" />;
    default:
      return <Circle size={16} className="text-muted-foreground" />;
  }
}

export default function RunPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = use(params);
  const { client } = useSession();
  const router = useRouter();
  const action = useAction();
  const path = `/pipelines/${encodeURIComponent(id)}`;
  const run = useData<Run>(path);
  const artifacts = useData<Artifact[]>(`${path}/artifacts`);
  const [step, setStep] = useState("");
  const [lines, setLines] = useState<RunLine[]>([]);

  useEffect(() => {
    const abort = new AbortController();
    const output = gather<RunLine>(setLines);
    client
      .stream(
        `${path}/logs/stream`,
        (event, data) => {
          if (event !== "end") output.add(data as RunLine);
        },
        abort.signal
      )
      .catch(() => {}); // the state of the run is loaded separately
    return () => {
      abort.abort();
      output.stop();
    };
  }, [client, path]);

  const save = (artifact: Artifact) =>
    action.run(async () => {
      const response = await client.fetch(`/api/v1${path}/artifacts/${artifact.id}`);
      const url = URL.createObjectURL(await response.blob());
      const a = document.createElement("a");
      a.href = url;
      a.download = artifact.path.split("/").pop() ?? "artifact";
      a.click();
      URL.revokeObjectURL(url);
    });

  return (
    <Loaded from={run}>
      {(r) => {
        const live = r.status === "running" || r.status === "pending";
        const shown = step ? lines.filter((l) => l.step_name === step) : lines;
        return (
          <>
            <PageHeader
              title={
                <span className="flex flex-wrap items-center gap-3">
                  <Link href={`/projects/${r.project_id}`} className="hover:underline">
                    {r.project_id}
                  </Link>
                  #{r.number}
                  <StatusBadge status={r.status} />
                </span>
              }
              description={
                <>
                  {r.commit_message && <p>{r.commit_message}</p>}
                  <p>
                    {r.branch} {r.commit && <span className="font-mono">{shortHash(r.commit)}</span>}, {r.event} by{" "}
                    {r.triggered_by}, {formatDate(r.created_at)}
                    {r.started_at && `, ${between(r.started_at, r.finished_at)}`}
                  </p>
                </>
              }
            >
              {live ? (
                <Button
                  size="sm"
                  variant="outline"
                  loading={action.busy}
                  onClick={() => void action.run(() => client.post(`${path}/cancel`)).then(run.reload)}
                >
                  Cancel
                </Button>
              ) : (
                <Button
                  size="sm"
                  variant="outline"
                  loading={action.busy}
                  onClick={() =>
                    void action.run(async () => {
                      const next = await client.post<Run>(`${path}/retry`);
                      router.push(`/pipelines/${next.id}`);
                    })
                  }
                >
                  Run again
                </Button>
              )}
            </PageHeader>
            <ErrorNote>{action.error}</ErrorNote>
            {r.error && <ErrorNote>{r.error}</ErrorNote>}
            {r.image && (
              <p className="break-all text-sm text-muted-foreground">
                Built <span className="font-mono text-foreground">{r.image}</span>
                {r.deployment_id && " and started its deployment"}.
                {r.waits_for && ` It is deployed to ${r.waits_for} when the rollout there has ended.`}
              </p>
            )}
            <div className="grid gap-6 xl:grid-cols-[20rem_minmax(0,1fr)]">
              <div className="space-y-6">
                <Section title="Steps">
                  {r.steps.length === 0 && <Empty>{live ? "Waiting for a free place." : "No step has run."}</Empty>}
                  {r.steps.map((s) => (
                    <button
                      key={`${s.stage_name}/${s.step_name}`}
                      aria-pressed={step === s.step_name}
                      onClick={() => setStep(step === s.step_name ? "" : s.step_name)}
                      className={cn(
                        "flex w-full items-center gap-3 border-t border-border/50 px-6 py-3 text-left text-sm hover:bg-accent/30",
                        step === s.step_name && "bg-accent/50"
                      )}
                    >
                      <StepIcon status={s.status} />
                      <span className="min-w-0 flex-1 truncate">
                        {s.stage_name && <span className="text-muted-foreground">{s.stage_name} / </span>}
                        {s.step_name}
                      </span>
                      {s.duration > 0 && (
                        <span className="text-xs text-muted-foreground">{formatDuration(s.duration / 1e9)}</span>
                      )}
                    </button>
                  ))}
                </Section>
                {artifacts.data && artifacts.data.length > 0 && (
                  <Section title="Artifacts">
                    {artifacts.data.map((a) => (
                      <Row key={a.id}>
                        <span className="min-w-0 flex-1 truncate text-sm">
                          {a.path.split("/").pop()}{" "}
                          <span className="text-xs text-muted-foreground">{formatBytes(a.size)}</span>
                        </span>
                        <Button
                          size="icon-sm"
                          variant="ghost"
                          aria-label={`Download ${a.path.split("/").pop()}`}
                          onClick={() => void save(a)}
                        >
                          <Download size={14} />
                        </Button>
                      </Row>
                    ))}
                  </Section>
                )}
              </div>
              <Section title={step ? `Output of ${step}` : "Output"}>
                <Output
                  empty={live ? "Waiting for output." : "There is no output."}
                  lines={shown.map((l) => ({
                    prefix: step ? undefined : l.step_name,
                    text: l.line,
                    tone: l.stream === "stderr" ? "warn" : undefined,
                  }))}
                />
              </Section>
            </div>
          </>
        );
      }}
    </Loaded>
  );
}
