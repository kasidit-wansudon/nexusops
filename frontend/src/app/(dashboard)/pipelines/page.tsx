"use client";

import { Search } from "lucide-react";
import { useState } from "react";
import { RunList } from "@/components/lists";
import { Empty, Loaded, PageHeader, Section } from "@/components/shared";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useData } from "@/lib/session";
import type { Run } from "@/lib/types";

export default function PipelinesPage() {
  const runs = useData<Run[]>("/pipelines");
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState("all");
  return (
    <>
      <PageHeader title="Pipelines" description="The last 100 runs of all projects. Start one from the page of its project." />
      <div className="flex flex-wrap items-center gap-4">
        <div className="w-full max-w-md">
          <Input
            placeholder="Search by project, branch or commit"
            aria-label="Search pipelines"
            icon={<Search size={16} />}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </div>
        <div className="flex flex-wrap gap-1">
          {["all", "running", "success", "failed", "cancelled"].map((name) => (
            <Button
              key={name}
              size="sm"
              variant={status === name ? "secondary" : "ghost"}
              aria-pressed={status === name}
              onClick={() => setStatus(name)}
            >
              {name}
            </Button>
          ))}
        </div>
      </div>
      <Section title="Runs">
        <Loaded from={runs}>
          {(all) => {
            const wanted = search.toLowerCase();
            const list = all.filter(
              (r) =>
                (status === "all" || r.status === status) &&
                `${r.project_id} ${r.branch} ${r.commit} ${r.commit_message}`.toLowerCase().includes(wanted)
            );
            return list.length === 0 && all.length > 0 ? <Empty>No run matches.</Empty> : <RunList runs={list} />;
          }}
        </Loaded>
      </Section>
    </>
  );
}
