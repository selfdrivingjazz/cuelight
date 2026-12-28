import * as React from "react";
import { Link } from "@tanstack/react-router";
import { useMutation, useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import type { components } from "@cuelight/api-client";
import { Button, Card, CardContent, CardHeader, CardTitle, StatusBadge, TanStackDataTable } from "@cuelight/controller-ui";
import { api, readApiResult } from "./api";
import { useAuth } from "./auth";
import { isScreenOffline } from "./fleet-visual";
import { LoadingCard, QueryError, formatWhen, getNodeStatus, hasScope, listNodes, queryKeys } from "./kit";

type NodeCache = components["schemas"]["NodeCache"];
type CachePolicy = components["schemas"]["CachePolicy"];
type CacheOverride = components["schemas"]["CacheOverride"];
type NodeReport = components["schemas"]["NodeReport"];
type CachedFile = components["schemas"]["CachedFile"];

const cacheKey = (nodeId: string) => ["controller", "cache", nodeId] as const;
const policyKey = ["controller", "cache-policy"] as const;

async function getNodeCache(nodeId: string) { return readApiResult(await api.GET("/nodes/{nodeId}/cache", { params: { path: { nodeId } } })); }

/** Players sync their cache at least every 30 seconds while running. */
const staleAfterMs = 120_000;

export type NotSavingReason = "off" | "old" | "stale" | "unknown" | "low" | "pending";
export const notSavingLabel: Record<NotSavingReason, string> = { off: "Off", old: "Old player", low: "Low disk space", stale: "No recent report", unknown: "Disk space unknown", pending: "Waiting for settings" };

/**
 * `status` is null for a screen that has never connected. `old` says the player
 * cannot save files, so any report it left is not an inventory, whatever the switch says.
 */
export function cacheState(cache: NodeCache, status: NodeReport | null, now = Date.now()): { offline: boolean; old: boolean; reason?: NotSavingReason } {
  const offline = !status || isScreenOffline(status, now);
  const old = cache.supported === false;
  const reported = cache.reportedAt ? Date.parse(cache.reportedAt) : undefined;
  const reason = !cache.policy.enabled ? "off"
    : old ? "old"
    : !offline && (reported === undefined || now - reported > staleAfterMs) ? "stale"
    : cache.report?.diskUnknown ? "unknown"
    : cache.report && cache.report.freeBytes <= cache.policy.minFreeBytes ? "low"
    : cache.report && !cache.report.budgetBytes ? "pending"
    : undefined;
  return { offline, old, reason };
}

const gib = 2 ** 30;

export function formatBytes(bytes: number): string {
  const [value, unit] = bytes >= gib ? [bytes / gib, "GiB"] : bytes >= 2 ** 20 ? [bytes / 2 ** 20, "MiB"] : [bytes / 1024, "KiB"];
  return `${value.toLocaleString(undefined, { maximumFractionDigits: unit === "GiB" ? 1 : 0 })} ${unit}`;
}

const toGiB = (bytes: number) => String(Number((bytes / gib).toPrecision(7)));
const toMbit = (bytesPerSec: number) => String(bytesPerSec / 125_000);

const numberFields = [
  { key: "maxBytes", label: "Maximum size (GiB)", show: toGiB, parse: (value: number) => Math.round(value * gib) },
  { key: "minFreeBytes", label: "Minimum free space (GiB)", show: toGiB, parse: (value: number) => Math.round(value * gib) },
  { key: "backgroundBytesPerSec", label: "Background download limit (Mbit/s, 0 = unlimited)", show: toMbit, parse: (value: number) => Math.round(value * 125_000) },
] as const;

const inputClass = "mt-1.5 h-9 w-full rounded-md border border-input bg-card px-3 text-sm";

/**
 * The fleet default, or one screen's override when `defaults` is given: a blank
 * field then follows the default shown in its place.
 */
function PolicyForm({ value, defaults, pending, disabled, onSave }: { value: CacheOverride; defaults?: CachePolicy; pending: boolean; disabled: boolean; onSave: (next: CacheOverride) => void }) {
  const initial = {
    enabled: value.enabled === undefined ? "" : value.enabled ? "on" : "off",
    ...Object.fromEntries(numberFields.map((field) => [field.key, value[field.key] === undefined ? "" : field.show(value[field.key]!)])),
  } as Record<"enabled" | (typeof numberFields)[number]["key"], string>;
  const [draft, setDraft] = React.useState(initial);
  const dirty = Object.entries(draft).some(([key, text]) => text !== initial[key as keyof typeof initial]);
  const submit = (event: React.FormEvent) => {
    event.preventDefault();
    const next: CacheOverride = {};
    if (draft.enabled) next.enabled = draft.enabled === "on";
    for (const field of numberFields) {
      if (draft[field.key] !== "") next[field.key] = draft[field.key] === initial[field.key] ? value[field.key] : field.parse(Number(draft[field.key]));
    }
    onSave(next);
  };
  return <form onSubmit={submit}>
    <fieldset disabled={disabled || pending} className="grid gap-4 sm:grid-cols-2">
      <label className="text-sm font-medium">Saving
        <select className={inputClass} value={draft.enabled} onChange={(event) => setDraft({ ...draft, enabled: event.currentTarget.value })}>
          {defaults && <option value="">Default ({defaults.enabled ? "On" : "Off"})</option>}
          <option value="on">On</option>
          <option value="off">Off</option>
        </select>
      </label>
      {numberFields.map((field) => <label key={field.key} className="text-sm font-medium">{field.label}
        <input className={inputClass} type="number" inputMode="decimal" min={field.key === "maxBytes" ? 1 / gib : 0} step="any" required={!defaults} placeholder={defaults ? `Default (${field.show(defaults[field.key])})` : undefined} value={draft[field.key]} onChange={(event) => setDraft({ ...draft, [field.key]: event.currentTarget.value })} />
      </label>)}
      {!disabled && <div className="flex flex-wrap gap-2 sm:col-span-2">
        <Button type="submit" disabled={!dirty}>{pending ? "Saving…" : "Save"}</Button>
        {defaults && Object.keys(value).length > 0 && <Button type="button" variant="secondary" onClick={() => onSave({})}>Use default</Button>}
      </div>}
    </fieldset>
  </form>;
}

export function CachePolicyCard() {
  const { operator } = useAuth();
  const client = useQueryClient();
  const policy = useQuery({ queryKey: policyKey, queryFn: async () => readApiResult(await api.GET("/cache-policy")) });
  const save = useMutation({
    mutationFn: async (next: CacheOverride) => readApiResult(await api.PUT("/cache-policy", { body: next as CachePolicy })),
    onSuccess: (saved) => {
      client.setQueryData(policyKey, saved);
      void client.invalidateQueries({ queryKey: ["controller", "cache"] });
    },
  });
  if (policy.isPending) return <LoadingCard />;
  if (policy.isError) return <QueryError error={policy.error} retry={() => void policy.refetch()} />;
  return <Card><CardHeader><CardTitle>Saved files on screens</CardTitle></CardHeader><CardContent className="space-y-3">
    <PolicyForm key={JSON.stringify(policy.data)} value={policy.data} pending={save.isPending} disabled={!hasScope(operator, "node_write")} onSave={(next) => save.mutate(next)} />
    <p role="status" className="text-sm text-muted-foreground">{save.isSuccess ? "Saved" : ""}</p>
    {save.isError && <p role="alert" className="text-sm text-status-danger">{save.error.message}</p>}
  </CardContent></Card>;
}

const fileStates: Record<CachedFile["state"], string> = { ready: "Saved", partial: "Partial", pinned: "In use" };
const fileLimit = 50;

function FileList({ files, truncated }: { files: CachedFile[]; truncated: boolean }) {
  const [all, setAll] = React.useState(false);
  if (!files.length) return <p className="text-sm text-muted-foreground">No saved files.</p>;
  return <div className="space-y-2">
    <TanStackDataTable caption="Saved files" rows={all ? files : files.slice(0, fileLimit)} rowKey={(file) => file.digest} columns={[
      { key: "title", header: "Title", render: (file) => <span className="block min-w-0 break-words [overflow-wrap:anywhere]">{file.title ?? `Untitled ${file.digest.slice(0, 8)}`}</span> },
      { key: "size", header: "Size", render: (file) => <span className="whitespace-nowrap tabular-nums">{formatBytes(file.bytes)}</span> },
      { key: "state", header: "State", render: (file) => <span className="whitespace-nowrap">{fileStates[file.state]}</span> },
    ]} />
    {!all && files.length > fileLimit && <Button variant="secondary" size="sm" onClick={() => setAll(true)}>Show all {files.length}</Button>}
    {truncated && <p className="text-sm text-muted-foreground">The screen has more files than listed.</p>}
  </div>;
}

function Figure({ label, value }: { label: string; value: string }) {
  return <div className="min-w-0"><dt className="eyebrow">{label}</dt><dd className="mt-1 text-xl font-semibold tabular-nums tracking-tight">{value}</dd></div>;
}

export function NodeCacheCard({ nodeId }: { nodeId: string }) {
  const { operator } = useAuth();
  const client = useQueryClient();
  const cache = useQuery({ queryKey: cacheKey(nodeId), queryFn: () => getNodeCache(nodeId), refetchInterval: 10_000 });
  const status = useQuery({ queryKey: queryKeys.nodeStatus(nodeId), queryFn: () => getNodeStatus(nodeId), refetchInterval: 15_000 });
  const fleet = useQuery({ queryKey: policyKey, queryFn: async () => readApiResult(await api.GET("/cache-policy")) });
  const [confirming, setConfirming] = React.useState(false);
  const save = useMutation({
    mutationFn: async (next: CacheOverride) => readApiResult(await api.PUT("/nodes/{nodeId}/cache", { params: { path: { nodeId } }, body: next })),
    onSuccess: (value) => client.setQueryData(cacheKey(nodeId), value),
  });
  const clear = useMutation({
    mutationFn: async () => readApiResult(await api.POST("/nodes/{nodeId}/cache/clear", { params: { path: { nodeId } } })),
    onSuccess: (value) => { client.setQueryData(cacheKey(nodeId), value); setConfirming(false); },
  });
  const failed = [cache, status, fleet].find((query) => query.isError);
  if (failed?.error) return <div className="lg:col-span-2"><QueryError error={failed.error} retry={() => void failed.refetch()} /></div>;
  if (!cache.data || status.data === undefined || !fleet.data) return <div className="lg:col-span-2"><LoadingCard /></div>;
  const { report, override, clearPending, reportedAt } = cache.data;
  const { offline, old, reason } = cacheState(cache.data, status.data);
  const canWrite = hasScope(operator, "node_write");
  // An old player's last report no longer describes its disk.
  const shown = old ? undefined : report;
  return <Card className="lg:col-span-2" aria-labelledby="saved-files-title">
    <CardHeader className="flex-row flex-wrap items-center justify-between gap-2">
      <CardTitle id="saved-files-title">Saved files</CardTitle>
      <div className="flex flex-wrap gap-1.5">
        {offline && <StatusBadge tone="danger">Offline</StatusBadge>}
        {reason ? <StatusBadge tone={reason === "off" ? "neutral" : "warning"}>{reason !== "stale" && "Not saving: "}{notSavingLabel[reason]}</StatusBadge> : !offline && <StatusBadge tone="success">Saving on</StatusBadge>}
        {old && reason !== "old" && <StatusBadge tone="warning">{notSavingLabel.old}</StatusBadge>}
      </div>
    </CardHeader>
    <CardContent className="space-y-5">
      {old && <p className="text-sm">Update this screen's player to save files.</p>}
      {shown ? <>
        <div className="space-y-2">
          <dl className="grid grid-cols-3 gap-3">
            <Figure label="Used" value={formatBytes(shown.usedBytes)} />
            <Figure label="Player limit" value={shown.budgetBytes ? formatBytes(shown.budgetBytes) : "Unknown"} />
            <Figure label="Free disk" value={shown.diskUnknown ? "Unknown" : formatBytes(shown.freeBytes)} />
          </dl>
          {shown.budgetBytes ? <div aria-hidden="true" className="h-1.5 overflow-hidden rounded-full bg-muted"><div className="h-full bg-primary" style={{ width: `${Math.min(100, (shown.usedBytes / shown.budgetBytes) * 100)}%` }} /></div> : null}
          {shown.reservedBytes > 0 && <p className="text-sm">{formatBytes(shown.reservedBytes)} reserved for downloads</p>}
          <p className="text-sm text-muted-foreground">Since launch: {formatBytes(shown.bytesFetched)} downloaded · {formatBytes(shown.bytesServed)} served</p>
          {(offline || reason === "stale") && reportedAt && <p className="text-sm text-muted-foreground">As of <time dateTime={reportedAt}>{formatWhen(reportedAt)}</time></p>}
        </div>
        {shown.lastError && <p className="rounded-md border border-status-danger/40 bg-status-danger/5 p-3 text-sm [overflow-wrap:anywhere]"><strong>Last error:</strong> {shown.lastError}</p>}
        <FileList files={shown.files} truncated={shown.truncated} />
        {(shown.reclaimedBytes > 0 || shown.protectedBytes > 0) && <p className="text-sm text-muted-foreground">Last clear freed {formatBytes(shown.reclaimedBytes)}{shown.protectedBytes > 0 && `, kept ${formatBytes(shown.protectedBytes)} in use`}.</p>}
      </> : !old && reason !== "stale" && <p className="text-sm text-muted-foreground">No report from this screen yet.</p>}
      <div className="flex flex-wrap items-center gap-2">
        {canWrite && shown && !clearPending && (confirming
          ? <div role="group" aria-label="Confirm clear" className="flex flex-wrap items-center gap-2">
            <span className="text-sm">Delete saved files{offline ? " when it reconnects" : ""}?</span>
            <Button variant="ghost" autoFocus onClick={() => setConfirming(false)} disabled={clear.isPending}>Cancel</Button>
            <Button variant="danger" onClick={() => clear.mutate()} disabled={clear.isPending}>Delete</Button>
          </div>
          : <Button variant="secondary" onClick={() => setConfirming(true)}>Clear saved files</Button>)}
        <p role="status" className="text-sm">{clearPending ? (offline || old ? "Clear waiting for the screen." : "Clearing…") : ""}</p>
      </div>
      {clear.isError && <p role="alert" className="text-sm text-status-danger">{clear.error.message}</p>}
      <section aria-label="Storage settings" className="space-y-3 border-t border-border pt-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <StatusBadge tone={Object.keys(override).length ? "info" : "neutral"}>{Object.keys(override).length ? "Custom settings" : "Fleet default"}</StatusBadge>
          <Link className="text-sm text-primary hover:underline" to="/settings">Change default</Link>
        </div>
        <PolicyForm key={JSON.stringify(override)} value={override} defaults={fleet.data} pending={save.isPending} disabled={!canWrite} onSave={(next) => save.mutate(next)} />
        {save.isError && <p role="alert" className="text-sm text-status-danger">{save.error.message}</p>}
      </section>
    </CardContent>
  </Card>;
}

/** Which screens are not saving files, and why. Renders nothing when all are. */
export function NotSavingSummary() {
  const search = { limit: 100 };
  const nodes = useQuery({ queryKey: queryKeys.nodes(search), queryFn: () => listNodes(search) });
  const items = (nodes.data?.items ?? []).filter((node) => node.credentialState === "active");
  const caches = useQueries({ queries: items.map((node) => ({ queryKey: cacheKey(node.id), queryFn: () => getNodeCache(node.id), refetchInterval: 30_000 })) });
  const statuses = useQueries({ queries: items.map((node) => ({ queryKey: queryKeys.nodeStatus(node.id), queryFn: () => getNodeStatus(node.id), staleTime: 5_000, refetchInterval: 30_000 })) });
  const rows = items.flatMap((node, index) => {
    const cache = caches[index]?.data;
    const status = statuses[index]?.data;
    if (!cache || status === undefined) return [];
    const { offline, old, reason } = cacheState(cache, status);
    return reason ? [{ node, offline, old, reason }] : [];
  });
  // One unreadable screen must not push the wall around; say so only when none can be read.
  if (items.length && caches.every((query) => query.isError)) return <p className="text-sm text-muted-foreground">Storage status unavailable.</p>;
  if (!rows.length) return null;
  return <details className="rounded-lg border border-status-warning/40 bg-card">
    <summary className="cursor-pointer px-4 py-3 text-sm font-medium">Saved files · {rows.length} {rows.length === 1 ? "screen" : "screens"} to check</summary>
    <ul className="grid gap-x-6 border-t border-border px-4 py-2 sm:grid-cols-2 xl:grid-cols-3">
      {rows.map(({ node, offline, old, reason }) => <li key={node.id} className="flex items-baseline justify-between gap-3 py-1.5 text-sm">
        <Link className="min-w-0 truncate font-medium text-primary hover:underline" to="/screens/$nodeId/system" params={{ nodeId: node.id }}>{node.name}</Link>
        <span className="shrink-0 text-muted-foreground">{notSavingLabel[reason]}{old && reason !== "old" && " · old player"}{offline && " · offline"}</span>
      </li>)}
    </ul>
  </details>;
}
