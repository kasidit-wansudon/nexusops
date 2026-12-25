"use client";

import { Bell, LogOut, Menu } from "lucide-react";
import Link from "next/link";
import { Button } from "@/components/ui/button";
import { useData, useSession } from "@/lib/session";
import type { Alert } from "@/lib/types";

export function Header({ onMenu }: { onMenu: () => void }) {
  const { me, signOut } = useSession();
  const alerts = useData<Alert[]>("/alerts");
  const open = alerts.data?.filter((a) => !a.acknowledged_by).length ?? 0;
  return (
    <header className="sticky top-0 z-30 flex h-16 items-center justify-between border-b border-border bg-card/80 px-4 backdrop-blur-sm sm:px-6">
      <Button variant="ghost" size="icon" aria-label="Open menu" onClick={onMenu} className="lg:hidden">
        <Menu size={18} />
      </Button>
      <div className="ml-auto flex items-center gap-3">
        <Link
          href="/monitoring"
          aria-label={open ? `${open} new alerts` : "No new alerts"}
          className="relative rounded-md p-2 hover:bg-accent"
        >
          <Bell size={18} />
          {open > 0 && (
            <span className="absolute right-0.5 top-0.5 flex h-4 min-w-4 items-center justify-center rounded-full bg-nexus-red-500 px-1 text-[10px] font-bold text-white">
              {open}
            </span>
          )}
        </Link>
        {me && (
          <div className="text-right">
            <p className="text-sm font-medium leading-tight">{me.user.name}</p>
            <p className="text-xs text-muted-foreground">{me.user.role}</p>
          </div>
        )}
        <Button variant="ghost" size="icon" aria-label="Sign out" title="Sign out" onClick={signOut}>
          <LogOut size={16} />
        </Button>
      </div>
    </header>
  );
}
