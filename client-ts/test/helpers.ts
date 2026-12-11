import { readFileSync } from "node:fs";

/** Lit une fixture du contrat partagé avec les tests Go (../../../contract). */
export function fixture(name: string): unknown {
  return JSON.parse(readFileSync(new URL(`../../../contract/${name}`, import.meta.url), "utf8"));
}

export interface Call {
  url: string;
  method: string;
  headers: Headers;
  body: string | undefined;
  credentials: RequestCredentials | undefined;
}

type Reply = { status?: number; json?: unknown; text?: string } | Error;

/** fetch factice : rejoue les réponses dans l'ordre (la dernière se répète). */
export function fakeFetch(replies: Reply[]): { fetch: typeof fetch; calls: Call[] } {
  const calls: Call[] = [];
  let i = 0;
  const f = (async (input: string | URL | Request, init?: RequestInit) => {
    calls.push({
      url: String(input),
      method: init?.method ?? "GET",
      headers: new Headers(init?.headers),
      body: init?.body as string | undefined,
      credentials: init?.credentials,
    });
    const r = replies[Math.min(i++, replies.length - 1)]!;
    if (r instanceof Error) throw r;
    const text = r.text ?? (r.json === undefined ? "" : JSON.stringify(r.json));
    return new Response(text, { status: r.status ?? 200, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
  return { fetch: f, calls };
}
