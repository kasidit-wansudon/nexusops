"use client";

import Link from "next/link";
import { Empty, EnvironmentBadge, ErrorNote, Loaded, PageHeader, Row, Section, StatusBadge } from "@/components/shared";
import { Button } from "@/components/ui/button";
import { useAction, useData, useSession } from "@/lib/session";
import type { Alert, Component, Deployment } from "@/lib/types";
import { formatBytes, formatDate } from "@/lib/utils";

export default function MonitoringPage() {
  const { client, can } = useSession();
  const action = useAction();
  const alerts = useData<Alert[]>("/alerts");
  const components = useData<Component[]>(can("project.read") ? "/components" : null);
  const deployments = useData<Deployment[]>("/deployments");
  return (
    <>
      <PageHeader
        title="Monitoring"
        description={
          <>
            Every service is checked every 10 seconds. Prometheus can read more at{" "}
            <span className="font-mono">{client.url}/metrics</span>.
          </>
        }
      />
      <ErrorNote>{action.error}</ErrorNote>
      <Section title="Alerts">
        <Loaded from={alerts}>
          {(list) =>
            list.length === 0 ? (
              <Empty>Nothing is wrong.</Empty>
            ) : (
              list.map((a) => (
                <Row key={a.id}>
                  <div className="min-w-0 flex-1">
                    <p className="text-sm font-medium text-nexus-red-400">{a.title}</p>
                    <p className="text-xs text-muted-foreground">
                      {a.severity}, since {formatDate(a.started_at)}
                    </p>
                  </div>
                  {a.acknowledged_by ? (
                    <span className="text-xs text-muted-foreground">seen by {a.acknowledged_by}</span>
                  ) : (
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() =>
                        void action.run(() => client.post(`/alerts/${a.id}/acknowledge`)).then(alerts.reload)
                      }
                    >
                      I have seen it
                    </Button>
                  )}
                </Row>
              ))
            )
          }
        </Loaded>
      </Section>
      <Section title="Services">
        <Loaded from={deployments}>
          {(all) => {
            const list = all.filter((d) => d.status === "active");
            if (list.length === 0) return <Empty>No service is running.</Empty>;
            return list.map((d) => (
              <Row key={d.id}>
                <div className="min-w-0 flex-1">
                  <p className="flex flex-wrap items-center gap-2 text-sm font-medium">
                    <Link href={`/projects/${d.project_id}`} className="hover:underline">
                      {d.project_id}
                    </Link>
                    <EnvironmentBadge name={d.environment} />
                  </p>
                  <p className="mt-0.5 text-xs text-muted-foreground">
                    {d.health.ready} of {d.spec.replicas} ready, {d.health.cpu.toFixed(2)} cores,{" "}
                    {formatBytes(d.health.memory)}, checked {formatDate(d.health.checked_at)}
                  </p>
                  {d.health.message && <p className="mt-1 text-xs text-nexus-red-400">{d.health.message}</p>}
                </div>
                <StatusBadge status={d.health.status} />
              </Row>
            ));
          }}
        </Loaded>
      </Section>
      {can("project.read") && (
        <Section title="Platform">
          <Loaded from={components}>
            {(list) =>
              list.map((c) => (
                <Row key={c.name}>
                  <div className="min-w-0 flex-1">
                    <p className="text-sm font-medium">{c.name}</p>
                    {c.message && <p className="break-words text-xs text-nexus-red-400">{c.message}</p>}
                  </div>
                  <StatusBadge status={c.status} />
                </Row>
              ))
            }
          </Loaded>
        </Section>
      )}
    </>
  );
}
