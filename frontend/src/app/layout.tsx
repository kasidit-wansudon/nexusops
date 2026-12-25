import type { Metadata } from "next";
import { connection } from "next/server";
import { Inter, JetBrains_Mono } from "next/font/google";
import { SessionProvider } from "@/lib/session";
import "./globals.css";

const inter = Inter({ subsets: ["latin"], variable: "--font-inter" });
const jetbrainsMono = JetBrains_Mono({ subsets: ["latin"], variable: "--font-mono" });

export const metadata: Metadata = {
  title: "NexusOps",
  description: "Projects, pipelines and deployments of this NexusOps server.",
};

export default async function RootLayout({ children }: { children: React.ReactNode }) {
  // Read when the page is asked for, not when it is built: one image serves
  // every installation.
  await connection();
  const apiUrl = (process.env.NEXUS_API_URL || "http://localhost:8080").replace(/\/$/, "");
  return (
    <html lang="en" className="dark">
      <body className={`${inter.variable} ${jetbrainsMono.variable} font-sans antialiased`}>
        <SessionProvider apiUrl={apiUrl}>{children}</SessionProvider>
      </body>
    </html>
  );
}
