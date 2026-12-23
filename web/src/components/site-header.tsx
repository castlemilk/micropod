import React from "react";
import Link from "next/link";
import { Github } from "lucide-react";
import { SearchDialog } from "./search-dialog";
import type { SearchItem } from "@/lib/types";

export function SiteHeader({ searchItems }: { searchItems: SearchItem[] }) {
  return (
    <header className="sticky top-0 z-40 w-full border-b border-border bg-background/90 backdrop-blur">
      <div className="flex h-14 items-center gap-4 px-4 md:px-6">
        <a href="/micropod/" className="flex items-center gap-2 text-foreground">
          <svg viewBox="0 0 96 64" className="h-6 w-9" aria-hidden="true">
            <path
              fill="none"
              stroke="currentColor"
              strokeWidth="7"
              strokeLinecap="square"
              strokeLinejoin="round"
              d="M10 10H65L86 32L65 54H10ZM24 22V42M37 22V42M50 22V42M63 22L72 32L63 42"
            />
          </svg>
          <span className="font-semibold tracking-tight">micropod</span>
          <span className="rounded border border-border bg-card px-1.5 py-0.5 font-mono text-[10px] text-muted">
            api
          </span>
        </a>

        <nav className="ml-4 hidden items-center gap-4 text-sm text-muted md:flex">
          <Link href="/grpc/" className="hover:text-foreground">API</Link>
          <Link href="/mcp/" className="hover:text-foreground">MCP</Link>
          <Link href="/proto/" className="hover:text-foreground">Proto</Link>
          <span className="h-4 w-px bg-border" aria-hidden="true" />
          <a href="/micropod/docs/" className="hover:text-foreground">Docs</a>
          <a href="/micropod/benchmarks/" className="hover:text-foreground">Benchmarks</a>
          <a href="/micropod/blog/" className="hover:text-foreground">Blog</a>
        </nav>

        <div className="ml-auto flex items-center gap-3">
          <SearchDialog items={searchItems} />
          <a
            href="https://github.com/castlemilk/micropod"
            className="text-muted transition-colors hover:text-foreground"
            aria-label="GitHub repository"
          >
            <Github className="h-4 w-4" />
          </a>
        </div>
      </div>
    </header>
  );
}
