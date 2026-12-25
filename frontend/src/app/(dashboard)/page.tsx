"use client";

import { Activity, FolderKanban, GitBranch, Rocket } from "lucide-react";
import Link from "next/link";
import type { ReactNode } from "react";
import { ActivityList, DeploymentList, RunList } from "@/components/lists";
import { Loaded, PageHeader, Section } from "@/components/shared";
import { Card, CardContent } from "@/components/ui/card";
import { useData } from "@/lib/session";
import type { Activity as Event, Deployment, Project, Run } from "@/lib/types";

function Stat({ title, value, hint, icon }: { title: string; value: ReactNode; hint: string; icon: ReactNode }) {
  return (
    <Card>
      <CardContent className="flex items-start justify-between p-6">
        <div>
          <p className="text-sm font-medium text-muted-foreground">{title}</p>
          <p className="mt-2 text-2xl font-bold">{value}</p>
          <p className="mt-1 text-xs text-muted-foreground">{hint}</p>
        </div>
        <div className="rounded-lg bg-primary/10 p-2.5 text-primary">{icon}</div>
      </CardContent>
    </Card>
  );
}

export default function DashboardPage() {
  const projects = useData<Project[]>("/projects");
  const deployments = useData<Deployment[]>("/deployments");
  const runs = useData<Run[]>("/pipelines");
  const events = useData<Event[]>("/activity?limit=10");

  const active = deployments.data?.filter((d) => d.status === "active");
  const healthy = active?.filter((d) => d.health.status === "healthy").length;
  const ended = runs.data?.filter((r) => r.status === "success" || r.status === "failed");
  const passed = ended?.filter((r) => r.status === "success").length ?? 0;

  return (
    <>
      <PageHeader title="Dashboard" description="What runs on this server and what has happened lately." />
      <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
        <Stat title="Projects" value={projects.data?.length ?? "-"} hint="that you may see" icon={<FolderKanban size={20} />} />
        <Stat title="Running services" value={active?.length ?? "-"} hint="one per environment" icon={<Rocket size={20} />} />
        <Stat
          title="Healthy"
          value={active ? `${healthy} of ${active.length}` : "-"}
          hint="at the last check"
          icon={<Activity size={20} />}
        />
        <Stat
          title="Successful pipelines"
          value={ended?.length ? `${Math.round((passed / ended.length) * 100)}%` : "-"}
          hint={`of the last ${ended?.length ?? 0} runs`}
          icon={<GitBranch size={20} />}
        />
      </div>
      <div className="grid gap-6 xl:grid-cols-2">
        <Section title="Last deployments" action={<More href="/deployments" />}>
          <Loaded from={deployments}>{(list) => <DeploymentList list={list.slice(0, 5)} />}</Loaded>
        </Section>
        <Section title="Last pipelines" action={<More href="/pipelines" />}>
          <Loaded from={runs}>{(list) => <RunList runs={list.slice(0, 5)} />}</Loaded>
        </Section>
      </div>
      <Section title="Activity">
        <Loaded from={events}>{(list) => <ActivityList list={list} />}</Loaded>
      </Section>
    </>
  );
}

function More({ href }: { href: string }) {
  return (
    <Link href={href} className="text-xs font-medium text-primary hover:underline">
      View all
    </Link>
  );
}
