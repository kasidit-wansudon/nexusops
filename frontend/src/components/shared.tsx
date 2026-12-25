"use client";

import { AlertCircle, Loader2 } from "lucide-react";
import { useState, type FormEvent, type ReactNode, type SelectHTMLAttributes } from "react";
import { Badge } from "@/components/ui/badge";
import { Button, type ButtonProps } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Dialog } from "@/components/ui/dialog";
import { useAction, type Data } from "@/lib/session";
import { cn } from "@/lib/utils";

const variants: Record<string, "success" | "info" | "error" | "warning" | "secondary"> = {
  success: "success",
  active: "success",
  healthy: "success",
  running: "info",
  deploying: "info",
  failed: "error",
  down: "error",
  pending: "warning",
  degraded: "warning",
};

const names: Record<string, string> = { pending: "queued", superseded: "replaced" };

export function StatusBadge({ status }: { status: string }) {
  return (
    <Badge variant={variants[status] ?? "secondary"} dot>
      {names[status] ?? status}
    </Badge>
  );
}

export function EnvironmentBadge({ name }: { name: string }) {
  return (
    <span
      className={cn(
        "inline-flex items-center rounded border px-1.5 py-0.5 text-[11px] font-medium",
        name === "production"
          ? "border-nexus-red-400/20 bg-nexus-red-400/10 text-nexus-red-400"
          : "border-nexus-blue-400/20 bg-nexus-blue-400/10 text-nexus-blue-400"
      )}
    >
      {name}
    </span>
  );
}

export function PageHeader({
  title,
  description,
  children,
}: {
  title: ReactNode;
  description?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <div className="flex flex-wrap items-start justify-between gap-3">
      <div className="min-w-0">
        <h1 className="text-2xl font-bold tracking-tight">{title}</h1>
        {description && <div className="text-sm text-muted-foreground">{description}</div>}
      </div>
      {children && <div className="flex flex-wrap items-center gap-2">{children}</div>}
    </div>
  );
}

export function ErrorNote({ children }: { children: ReactNode }) {
  if (!children) return null;
  return (
    <div
      role="alert"
      className="flex items-start gap-2 rounded-lg border border-nexus-red-400/20 bg-nexus-red-400/10 p-3 text-sm text-nexus-red-400"
    >
      <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
      <span className="min-w-0 break-words">{children}</span>
    </div>
  );
}

export function Empty({ children }: { children: ReactNode }) {
  return <p className="px-6 py-10 text-center text-sm text-muted-foreground">{children}</p>;
}

// Loaded shows what useData has got: an error, a spinner, or the content.
export function Loaded<T>({ from, children }: { from: Data<T>; children: (data: T) => ReactNode }) {
  return (
    <>
      {from.error && <ErrorNote>{from.error}</ErrorNote>}
      {from.data !== undefined
        ? children(from.data)
        : !from.error && (
            <div className="flex justify-center py-10" role="status" aria-label="Loading">
              <Loader2 className="h-5 w-5 animate-spin text-muted-foreground" />
            </div>
          )}
    </>
  );
}

export function Section({
  title,
  action,
  children,
}: {
  title: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <Card className="min-w-0">
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-4">
        <CardTitle className="text-base">{title}</CardTitle>
        {action}
      </CardHeader>
      <CardContent className="p-0">{children}</CardContent>
    </Card>
  );
}

export function Row({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div
      className={cn(
        "flex flex-wrap items-center justify-between gap-x-4 gap-y-2 border-t border-border/50 px-6 py-3",
        className
      )}
    >
      {children}
    </div>
  );
}

export function Field({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <label className="block space-y-1.5">
      <span className="text-sm font-medium">{label}</span>
      {children}
      {hint && <span className="block text-xs text-muted-foreground">{hint}</span>}
    </label>
  );
}

export function Select(props: SelectHTMLAttributes<HTMLSelectElement>) {
  return (
    <select
      {...props}
      className={cn(
        "h-9 w-full rounded-md border border-input bg-card px-3 text-sm focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-50",
        props.className
      )}
    />
  );
}

export const roles = ["viewer", "developer", "admin", "owner"] as const;

export function RoleSelect({
  value,
  onChange,
  disabled,
  label = "Role",
}: {
  value: string;
  onChange: (role: string) => void;
  disabled?: boolean;
  label?: string;
}) {
  return (
    <Select
      aria-label={label}
      value={value}
      disabled={disabled}
      onChange={(e) => onChange(e.target.value)}
      className="w-32"
    >
      {roles.map((role) => (
        <option key={role}>{role}</option>
      ))}
    </Select>
  );
}

// FormButton opens a dialog with a form. submit gets the fields by name; the
// dialog closes when it succeeds and shows the error when it does not.
export function FormButton({
  label,
  title,
  description,
  submitLabel,
  danger,
  submit,
  children,
  ...button
}: {
  label: ReactNode;
  title: string;
  description?: string;
  submitLabel: string;
  danger?: boolean;
  submit: (fields: Record<string, string>) => Promise<unknown>;
  children?: ReactNode;
} & Omit<ButtonProps, "title" | "children" | "onSubmit">) {
  const [open, setOpen] = useState(false);
  const action = useAction();
  const close = () => {
    setOpen(false);
    action.clear();
  };
  const onSubmit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const fields: Record<string, string> = {};
    new FormData(e.currentTarget).forEach((value, key) => (fields[key] = String(value).trim()));
    if (await action.run(() => submit(fields))) close();
  };
  return (
    <>
      <Button size="sm" {...button} onClick={() => setOpen(true)}>
        {label}
      </Button>
      <Dialog open={open} onClose={close} title={title} description={description}>
        <form onSubmit={onSubmit} className="space-y-4">
          {children}
          <ErrorNote>{action.error}</ErrorNote>
          <div className="flex justify-end gap-2">
            <Button type="button" variant="ghost" onClick={close}>
              Cancel
            </Button>
            <Button type="submit" variant={danger ? "destructive" : "default"} loading={action.busy}>
              {submitLabel}
            </Button>
          </div>
        </form>
      </Dialog>
    </>
  );
}
