"use client";

import { useEffect, useRef } from "react";
import { cn, stripAnsi } from "@/lib/utils";

export interface OutputLine {
  prefix?: string;
  text: string;
  tone?: "error" | "warn" | "dim";
}

// Output shows lines like a terminal and stays at the end while new ones come,
// unless the reader has scrolled up.
export function Output({ lines, empty }: { lines: OutputLine[]; empty: string }) {
  const box = useRef<HTMLDivElement>(null);
  const atEnd = useRef(true);
  useEffect(() => {
    if (atEnd.current && box.current) box.current.scrollTop = box.current.scrollHeight;
  }, [lines]);
  return (
    <div
      ref={box}
      tabIndex={0}
      role="log"
      aria-label="Output"
      onScroll={(e) => {
        const el = e.currentTarget;
        atEnd.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
      }}
      className="scrollbar-thin h-[28rem] overflow-auto border-t border-border bg-nexus-gray-950 p-4 font-mono text-[13px] leading-relaxed"
    >
      {lines.length === 0 && <p className="text-muted-foreground">{empty}</p>}
      {lines.map((line, i) => (
        <div key={i} className="flex gap-3">
          {line.prefix && <span className="shrink-0 select-none text-muted-foreground">{line.prefix}</span>}
          <span
            className={cn(
              "min-w-0 whitespace-pre-wrap break-words",
              line.tone === "error" && "text-nexus-red-400",
              line.tone === "warn" && "text-yellow-400",
              line.tone === "dim" && "text-muted-foreground"
            )}
          >
            {stripAnsi(line.text) || " "}
          </span>
        </div>
      ))}
    </div>
  );
}
