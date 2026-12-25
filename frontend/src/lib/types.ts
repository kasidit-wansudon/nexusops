// The answers of the API server, see internal/platform/types.go.

export type Role = "owner" | "admin" | "developer" | "viewer";

export type RunStatus =
  | "pending"
  | "running"
  | "success"
  | "failed"
  | "cancelled"
  | "skipped";

export type DeployStatus =
  | "deploying"
  | "active"
  | "failed"
  | "superseded"
  | "stopped";

export type HealthStatus = "unknown" | "healthy" | "degraded" | "down";

export interface User {
  id: string;
  provider: string;
  login: string;
  name: string;
  email: string;
  avatar_url: string;
  role: Role;
  created_at: string;
  last_active: string | null;
}

export interface Me {
  user: User;
  permissions: string[];
}

export interface Project {
  id: string;
  name: string;
  description: string;
  repository: string;
  branch: string;
  team_id: string;
  members: Record<string, Role>;
  created_by: string;
  created_at: string;
  updated_at: string;
}

export interface Spec {
  provider: string;
  strategy: string;
  replicas: number;
  port: number;
  health_path: string;
}

export interface Deployment {
  id: string;
  project_id: string;
  environment: string;
  version: number;
  image: string;
  spec: Spec;
  status: DeployStatus;
  error?: string;
  deployed_by: string;
  run_id?: string;
  rollback_of?: string;
  url: string;
  replicas: { id: string; name: string; address: string }[];
  health: {
    status: HealthStatus;
    ready: number;
    message?: string;
    checked_at: string | null;
    cpu: number;
    memory: number;
  };
  started_at: string;
  finished_at: string | null;
  expires_at?: string;
}

export interface Step {
  stage_name: string;
  step_name: string;
  status: RunStatus;
  exit_code: number;
  error?: string;
  duration: number; // nanoseconds
}

export interface Run {
  id: string;
  project_id: string;
  number: number;
  status: RunStatus;
  error?: string;
  event: "push" | "pull_request" | "manual";
  pull_request?: number;
  branch: string;
  commit: string;
  commit_message: string;
  triggered_by: string;
  image?: string;
  deployment_id?: string;
  waits_for?: string; // environment in which a rollout has to end first
  steps: Step[];
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
}

export interface RunLine {
  step_name: string;
  line: string;
  stream: "stdout" | "stderr";
  timestamp: string;
}

export interface LogLine {
  timestamp: string;
  level: "debug" | "info" | "warn" | "error";
  message: string;
  labels?: Record<string, string>;
}

export interface Artifact {
  id: string;
  step_name: string;
  path: string;
  size: number;
  checksum: string;
  expires_at: string;
}

export interface Variable {
  key: string;
  value: string;
  updated_at: string;
}

export interface Activity {
  id: string;
  type: string;
  actor_id: string;
  actor_name: string;
  project_id: string;
  description: string;
  timestamp: string;
}

export interface Alert {
  id: string;
  title: string;
  severity: "critical" | "warning" | "info";
  project_id: string;
  environment: string;
  started_at: string;
  acknowledged_by: string;
}

export interface Component {
  name: string;
  status: HealthStatus;
  message?: string;
}

export interface ApiKey {
  id: string;
  key?: string;
  name: string;
  project_id: string;
  permissions: string[] | null;
  created_at: string;
  expires_at: string;
  last_used_at: string;
}

export interface Notifications {
  deploy_success: boolean;
  deploy_failure: boolean;
  pipeline_success: boolean;
  pipeline_failure: boolean;
  channels: string[];
}

export interface Team {
  id: string;
  name: string;
  description: string;
  members: { id: string; user_id: string; role: Role }[];
}
