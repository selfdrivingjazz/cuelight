import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import type { components } from "@cuelight/api-client";
import { Button, Card, CardContent, CardHeader, CardTitle, Pagination, TanStackDataTable } from "@cuelight/controller-ui";
import { api, readApiResult } from "./api";
import { useAuth } from "./auth";
import { hasScope, LoadingCard, QueryError } from "./kit";

type Target = { nodeId: string; mediaId?: never } | { mediaId: string; nodeId?: never };
type Interval = components["schemas"]["PlaybackInterval"];

const endings: Record<string, string> = {
  channel_changed: "Channel changed", program_changed: "Next programme", app_idle: "Left programme",
  app_error: "App error", app_restarted: "App restarted", observation_gap: "Reports stopped", unknown: "Unknown", failed: "Playback failed",
  off_air: "Off air", paused: "Paused", ended: "Finished", reassigned: "Reassigned", replaced: "Replaced",
  expired: "Time up", cleared: "Cleared", tuned: "Tuned away", republished: "Republished",
};

function when(value?: string) {
  return value ? <time dateTime={value}>{new Date(value).toLocaleString()}</time> : "—";
}

function dayRange(day: string) {
  if (!day) return {};
  const start = new Date(`${day}T00:00:00`);
  const from = start.toISOString();
  start.setDate(start.getDate() + 1);
  return { from, until: start.toISOString() };
}

export function PlaybackHistory(target: Target) {
  const { operator } = useAuth();
  const [day, setDay] = useState("");
  const [cursors, setCursors] = useState<string[]>([]);
  const enabled = hasScope(operator, "assignment_read");
  const cursor = cursors.at(-1);
  const query = useQuery({
    queryKey: ["controller", "playback-history", target, day, cursor],
    queryFn: async () => readApiResult(await api.GET("/playback-history", { params: { query: { ...target, ...dayRange(day), cursor } } })),
    refetchInterval: current => (!cursor && !day) || current.state.data?.items.some(item => !item.endedAt) ? 15000 : false,
    enabled,
  });
  if (!enabled) return null;
  const filter = (value: string) => { setDay(value); setCursors([]); };
  const title = target.mediaId ? "Where this played" : "Playback history";
  const next = query.data?.page.nextCursor;
  return <Card>
    <CardHeader><CardTitle>{title}</CardTitle></CardHeader>
    <CardContent className="space-y-3">
      <div className="flex items-center gap-2">
        <label className="flex items-center gap-2 text-sm">Date<input className="rounded-md border border-input bg-card px-2 py-1" type="date" value={day} onChange={event => filter(event.currentTarget.value)} /></label>
        {day && <Button size="sm" variant="ghost" onClick={() => filter("")}>All dates</Button>}
      </div>
      {query.isPending ? <LoadingCard /> : query.isError ? <QueryError error={query.error} retry={() => void query.refetch()} /> : <>
        <TanStackDataTable<Interval> caption={title} rows={query.data.items} rowKey={item => String(item.id)} empty={<p>No playback recorded.</p>} columns={[
          ...(target.mediaId ? [{ key: "screen", header: "Screen", render: (item: Interval) => <Link className="hover:text-primary" to="/screens/$nodeId/events" params={{ nodeId: item.nodeId }}>{item.screen}</Link> }] : []),
          { key: "title", header: "Media", render: item => <div className="max-w-md break-words">
            {item.mediaId && !target.mediaId ? <Link className="font-medium hover:text-primary" to="/library/media/$mediaId" params={{ mediaId: item.mediaId }}>{item.title || item.mediaId}</Link> : item.title || "Unknown"}
            <p className="text-xs text-muted-foreground">{item.source === "app" ? "App programme" : "Direct"}{item.channel && ` · ${item.channel}`}</p>
          </div> },
          { key: "start", header: "Started", render: item => when(item.startedAt) },
          { key: "end", header: "Ended", render: item => <>
            {item.outcome === "playing" ? "Playing" : item.outcome === "unknown" ? <>Last seen {when(item.lastSeen)}</> : when(item.endedAt)}
            {item.gapCount && item.gapSeconds != null && <p className="text-xs text-muted-foreground">{Math.round(item.gapSeconds)} s unobserved · {item.gapCount} {item.gapCount === 1 ? "gap" : "gaps"}</p>}
          </> },
          { key: "actor", header: "Requested by", render: item => item.requester || "—" },
          { key: "reason", header: "Reason", render: item => item.stopReason ? endings[item.stopReason] ?? "Unknown" : "—" },
        ]} />
        <Pagination page={{ previousCursor: cursor ?? null, nextCursor: next ?? null }} onPrevious={() => setCursors(cursors.slice(0, -1))} onNext={() => { if (next) setCursors([...cursors, next]); }} />
      </>}
    </CardContent>
  </Card>;
}
