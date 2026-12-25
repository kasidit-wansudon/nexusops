"use client";

import { useRouter } from "next/navigation";
import { useEffect, useState } from "react";
import { Header } from "@/components/header";
import { ErrorNote } from "@/components/shared";
import { Sidebar } from "@/components/sidebar";
import { useSession } from "@/lib/session";

export default function DashboardLayout({ children }: { children: React.ReactNode }) {
  const { client, ready, me, error } = useSession();
  const router = useRouter();
  const [menu, setMenu] = useState(false);
  const signedOut = ready && !client.token;
  useEffect(() => {
    if (signedOut) router.replace("/login");
  }, [signedOut, router]);

  if (!ready || signedOut) return null;
  return (
    <div className="min-h-screen bg-background">
      <Sidebar open={menu} onClose={() => setMenu(false)} />
      <div className="lg:pl-64">
        <Header onMenu={() => setMenu(true)} />
        <main className="space-y-6 p-4 sm:p-6">
          {error && <ErrorNote>{error}</ErrorNote>}
          {me && children}
        </main>
      </div>
    </div>
  );
}
