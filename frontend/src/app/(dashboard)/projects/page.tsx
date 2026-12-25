"use client";

import { Plus, Search } from "lucide-react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import { useState } from "react";
import { Empty, EnvironmentBadge, Field, FormButton, Loaded, PageHeader, StatusBadge } from "@/components/shared";
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { useData, useSession } from "@/lib/session";
import type { Deployment, Project } from "@/lib/types";

export default function ProjectsPage() {
  const { client, can } = useSession();
  const router = useRouter();
  const projects = useData<Project[]>("/projects");
  const deployments = useData<Deployment[]>("/deployments");
  const [search, setSearch] = useState("");

  return (
    <>
      <PageHeader title="Projects" description="Every project is one repository that becomes one service.">
        {can("project.write") && (
          <FormButton
            label={
              <>
                <Plus className="mr-2 h-3.5 w-3.5" />
                New project
              </>
            }
            title="New project"
            submitLabel="Create"
            submit={async (fields) => {
              const project = await client.post<Project>("/projects", fields);
              router.push(`/projects/${project.id}`);
            }}
          >
            <Field label="Name" hint="a-z, 0-9 and hyphens. It becomes part of the address of the service.">
              <Input name="name" required maxLength={40} pattern="[a-z0-9]([a-z0-9\-]*[a-z0-9])?" />
            </Field>
            <Field label="Repository" hint="Address to clone from. The server must be able to read it without a password.">
              <Input name="repository" required placeholder="https://github.com/you/project.git" />
            </Field>
            <Field label="Branch" hint="Pushes to this branch are built.">
              <Input name="branch" required defaultValue="main" />
            </Field>
            <Field label="Description">
              <Input name="description" />
            </Field>
          </FormButton>
        )}
      </PageHeader>
      <div className="max-w-md">
        <Input
          placeholder="Search projects"
          aria-label="Search projects"
          icon={<Search size={16} />}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
      </div>
      <Loaded from={projects}>
        {(all) => {
          const wanted = search.toLowerCase();
          const list = all.filter((p) => `${p.name} ${p.description}`.toLowerCase().includes(wanted));
          if (list.length === 0) {
            return (
              <Card>
                <Empty>{all.length === 0 ? "There is no project yet." : "No project matches."}</Empty>
              </Card>
            );
          }
          return (
            <div className="grid gap-4 md:grid-cols-2 xl:grid-cols-3">
              {list.map((p) => {
                const active = deployments.data?.filter((d) => d.project_id === p.id && d.status === "active") ?? [];
                return (
                  <Link key={p.id} href={`/projects/${p.id}`} className="min-w-0">
                    <Card className="h-full p-5 transition-colors hover:border-primary/40">
                      <p className="truncate font-semibold">{p.name}</p>
                      <p className="mt-1 text-sm text-muted-foreground">{p.description || p.repository}</p>
                      <div className="mt-4 space-y-2">
                        {active.map((d) => (
                          <div key={d.id} className="flex items-center justify-between gap-2 text-xs">
                            <span className="flex items-center gap-2">
                              <EnvironmentBadge name={d.environment} />v{d.version}
                            </span>
                            <StatusBadge status={d.health.status} />
                          </div>
                        ))}
                        {deployments.data && active.length === 0 && (
                          <p className="text-xs text-muted-foreground">not running</p>
                        )}
                      </div>
                    </Card>
                  </Link>
                );
              })}
            </div>
          );
        }}
      </Loaded>
    </>
  );
}
