"use client";

import { useState } from "react";
import { DeploymentList } from "@/components/lists";
import { Loaded, PageHeader, Section, Select } from "@/components/shared";
import { useData } from "@/lib/session";
import type { Deployment } from "@/lib/types";

export default function DeploymentsPage() {
  const deployments = useData<Deployment[]>("/deployments");
  const [environment, setEnvironment] = useState("");
  const names = [...new Set(deployments.data?.map((d) => d.environment))].sort();
  return (
    <>
      <PageHeader title="Deployments" description="The last 100 deployments of all projects." />
      <Section
        title="History"
        action={
          <Select
            aria-label="Environment"
            value={environment}
            onChange={(e) => setEnvironment(e.target.value)}
            className="w-44"
          >
            <option value="">all environments</option>
            {names.map((name) => (
              <option key={name}>{name}</option>
            ))}
          </Select>
        }
      >
        <Loaded from={deployments}>
          {(list) => <DeploymentList list={list.filter((d) => !environment || d.environment === environment)} />}
        </Loaded>
      </Section>
    </>
  );
}
