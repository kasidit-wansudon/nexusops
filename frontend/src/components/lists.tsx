"use client";

import { Clock, GitBranch, GitPullRequest } from "lucide-react";
import Link from "next/link";
import { Empty, EnvironmentBadge, Row, StatusBadge } from "@/components/shared";
import type { Activity, Deployment, Run } from "@/lib/types";
import { between, formatDate, shortHash } from "@/lib/utils";

export function RunList({ runs, showProject = true }: { runs: Run[]; showProject?: boolean }) {
  if (runs.length === 0) return <Empty>No pipeline has run yet.</Empty>;
  return runs.map((run) => (
    <Link key={run.id} href={`/pipelines/${run.id}`} className="block transition-colors hover:bg-accent/30">
      <Row>
        <div className="min-w-0 flex-1">
          <p className="truncate text-sm font-medium">
            {showProject && `${run.project_id} `}#{run.number}
            {run.commit_message && (
              <span className="font-normal text-muted-foreground"> {run.commit_message}</span>
            )}
          </p>
          <div className="mt-0.5 flex flex-wrap items-center gap-x-3 text-xs text-muted-foreground">
            <span className="flex items-center gap-1">
              {run.pull_request ? <GitPullRequest size={12} /> : <GitBranch size={12} />}
              {run.pull_request ? `#${run.pull_request} ${run.branch}` : run.branch}
            </span>
            {run.commit && <span className="font-mono">{shortHash(run.commit)}</span>}
            {run.started_at && (
              <span className="flex items-center gap-1">
                <Clock size={12} />
                {between(run.started_at, run.finished_at)}
              </span>
            )}
            <span>{formatDate(run.created_at)}</span>
          </div>
        </div>
        <StatusBadge status={run.status} />
      </Row>
    </Link>
  ));
}

export function DeploymentList({ list, showProject = true }: { list: Deployment[]; showProject?: boolean }) {
  if (list.length === 0) return <Empty>Nothing has been deployed yet.</Empty>;
  return list.map((d) => (
    <Row key={d.id}>
      <div className="min-w-0 flex-1">
        <p className="flex flex-wrap items-center gap-2 text-sm font-medium">
          {showProject && (
            <Link href={`/projects/${d.project_id}`} className="hover:underline">
              {d.project_id}
            </Link>
          )}
          <EnvironmentBadge name={d.environment} />v{d.version}
          {d.rollback_of && <span className="text-xs font-normal text-muted-foreground">rollback</span>}
        </p>
        <p className="mt-0.5 break-all font-mono text-xs text-muted-foreground">{d.image}</p>
        <p className="mt-0.5 text-xs text-muted-foreground">
          {formatDate(d.started_at)} by {d.deployed_by}, {d.spec.strategy}, took{" "}
          {between(d.started_at, d.finished_at)}
        </p>
        {d.error && <p className="mt-1 break-words text-xs text-nexus-red-400">{d.error}</p>}
      </div>
      <StatusBadge status={d.status} />
    </Row>
  ));
}

export function ActivityList({ list }: { list: Activity[] }) {
  if (list.length === 0) return <Empty>Nothing has happened yet.</Empty>;
  return list.map((item) => (
    <Row key={item.id}>
      <p className="min-w-0 flex-1 break-words text-sm">
        <span className="font-medium">{item.actor_name || item.actor_id}</span>{" "}
        <span className="text-muted-foreground">
          {item.project_id && `${item.project_id}: `}
          {item.description}
        </span>
      </p>
      <span className="text-xs text-muted-foreground">{formatDate(item.timestamp)}</span>
    </Row>
  ));
}
