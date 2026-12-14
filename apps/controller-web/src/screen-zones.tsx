import * as React from "react";
import { Link } from "@tanstack/react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import type { Node, components } from "@cuelight/api-client";
import { Button, Card, CardContent, CardHeader, CardTitle, EmptyState, Skeleton, StatusBadge, TanStackDataTable, useToast } from "@cuelight/controller-ui";
import { api, ApiRequestError, controllerBaseUrl, expectApiSuccess, readApiResult } from "./api";
import { useAuth } from "./auth";
import { compositionKeys } from "./components/CompositionField";
import { CompositionPreview, ContentFields, ContentKindSelect, inputClass, useMediaById } from "./composition-editor";
import { getComposition } from "./compositions";
import {
  cleanContent,
  contentKindLabels,
  contentKinds,
  contentProblems,
  contentSummary,
  defaultContent,
  formatCountdown,
  secondsRemaining,
  type CompositionContent,
  type CompositionLayer,
  type ContentKind,
} from "./composition-model";
import { LoadingCard, QueryError, formatWhen, getOptionalAssignment, getRelease, hasScope, queryKeys, shortId } from "./kit";

type Placement = components["schemas"]["Placement"];
type PlacementToken = components["schemas"]["PlacementToken"];

const placementKey = (nodeId: string) => ["controller", "node-placements", nodeId] as const;
const placementTokensKey = (nodeId: string) => ["controller", "node-placement-tokens", nodeId] as const;

/** The composition layout inside the screen's signed release: exactly what the screen renders and what placements are checked against. */
async function getAssignedLayout(releaseId: string): Promise<{ id: string; width: number; height: number; layers: CompositionLayer[] } | null> {
  const presentation = (await getRelease(releaseId)).payload.presentation;
  return presentation?.kind === "composition" && presentation.composition ? presentation.composition : null;
}

/** The snapshot plus the controller clock offset (server − local) measured when it arrived, so countdowns follow server time. */
async function getPlacements(nodeId: string) {
  const snapshot = readApiResult(await api.GET("/nodes/{nodeId}/placements", { params: { path: { nodeId } } }));
  const serverTime = Date.parse(snapshot.serverTime);
  return { snapshot, offsetMs: Number.isNaN(serverTime) ? 0 : serverTime - Date.now() };
}

function useNow(intervalMs: number): number {
  const [now, setNow] = React.useState(() => Date.now());
  React.useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), intervalMs);
    return () => window.clearInterval(timer);
  }, [intervalMs]);
  return now;
}

function placementErrorMessage(error: unknown): string {
  if (error instanceof ApiRequestError && error.status === 409) return `This screen is not showing this composition anymore. ${error.message}`;
  if (error instanceof ApiRequestError && error.status === 404) return `The zone or placement no longer exists. ${error.message}`;
  return error instanceof Error ? error.message : "The request failed.";
}

function PlacementSummary({ content }: { content: CompositionContent }) {
  const media = useMediaById(content.kind === "media" ? content.mediaId : undefined);
  return <span className="block min-w-0 break-words">{contentSummary(content, media.data?.title)}</span>;
}

function PlacementForm({ nodeId, layer }: { nodeId: string; layer: CompositionLayer }) {
  const client = useQueryClient();
  const toast = useToast();
  const kinds = contentKinds.filter((kind) => layer.allowedKinds.includes(kind));
  const [content, setContent] = React.useState<CompositionContent>(() => defaultContent(kinds[0] ?? "text"));
  const [ttlSeconds, setTtlSeconds] = React.useState(() => Math.min(300, layer.maxTtlSeconds));
  const problems = contentProblems(content);
  const ttlValid = Number.isInteger(ttlSeconds) && ttlSeconds >= 1 && ttlSeconds <= layer.maxTtlSeconds;
  const post = useMutation({
    mutationFn: async () => readApiResult(await api.POST("/nodes/{nodeId}/zones/{zoneId}/placements", {
      params: { path: { nodeId, zoneId: layer.id }, header: { "Idempotency-Key": crypto.randomUUID() } },
      body: { content: cleanContent(content), ttlSeconds },
    })),
    onSuccess: (placement) => {
      void client.invalidateQueries({ queryKey: placementKey(nodeId) });
      toast.success(`Showing in ${layer.name} until ${formatWhen(placement.expiresAt)}.`);
    },
  });
  const presets = [60, 300, 900, 3600, 14_400].filter((value) => value <= layer.maxTtlSeconds);
  const busy = post.isPending;
  const ttlId = React.useId();
  return <form className="space-y-3" onSubmit={(event) => { event.preventDefault(); post.mutate(); }}>
    <div className="grid gap-3 sm:grid-cols-[12rem_minmax(0,1fr)]">
      <ContentKindSelect label="Type" value={content.kind} kinds={kinds} disabled={busy} onChange={(kind) => { if (kind) setContent(defaultContent(kind)); }} />
      <div className="text-sm font-medium"><label htmlFor={ttlId}>Show for (seconds, up to {layer.maxTtlSeconds})</label>
        <div className="flex flex-wrap items-center gap-1.5">
          <input id={ttlId} className={`${inputClass} w-28 tabular-nums`} type="number" min={1} max={layer.maxTtlSeconds} step={1} required value={Number.isFinite(ttlSeconds) ? ttlSeconds : ""} disabled={busy} onChange={(event) => setTtlSeconds(event.currentTarget.value === "" ? Number.NaN : Number(event.currentTarget.value))} aria-invalid={!ttlValid} />
          {presets.map((value) => <Button key={value} type="button" variant={ttlSeconds === value ? "primary" : "secondary"} size="sm" className="mt-1" disabled={busy} onClick={() => setTtlSeconds(value)}>{formatCountdown(value)}</Button>)}
        </div>
      </div>
    </div>
    <ContentFields idPrefix={`placement-${layer.id}`} content={content} disabled={busy} onChange={setContent} />
    <div className="flex flex-wrap items-center gap-3">
      <Button type="submit" disabled={busy || problems.length > 0 || !ttlValid}>{busy ? "Posting…" : `Show in ${layer.name}`}</Button>
      {problems.length > 0 && <span className="text-xs text-muted-foreground">Content {problems.join("; ")}.</span>}
      {!ttlValid && <span className="text-xs text-destructive">Choose 1 to {layer.maxTtlSeconds} seconds.</span>}
    </div>
    <p className="text-xs text-muted-foreground">A new post replaces whatever this zone is showing now; the replaced content does not come back.</p>
    {post.isError && <p role="alert" className="text-sm text-destructive">{placementErrorMessage(post.error)}</p>}
  </form>;
}

const tokenLifetimes = [[3600, "1 hour"], [86_400, "1 day"], [604_800, "7 days"], [2_592_000, "30 days"], [7_776_000, "90 days"]] as const;

function PlacementTokensCard({ node, layers, canIssue, canRevoke }: { node: Node; layers: readonly CompositionLayer[]; canIssue: boolean; canRevoke: boolean }) {
  const client = useQueryClient();
  const toast = useToast();
  const open = layers.filter((layer) => layer.allowPlacements);
  const tokens = useQuery({ queryKey: placementTokensKey(node.id), queryFn: async () => readApiResult(await api.GET("/nodes/{nodeId}/placement-tokens", { params: { path: { nodeId: node.id } } })) });
  const [name, setName] = React.useState("");
  const [zoneIds, setZoneIds] = React.useState<string[]>([]);
  const [kinds, setKinds] = React.useState<ContentKind[]>(["text"]);
  const [maxTtlSeconds, setMaxTtlSeconds] = React.useState(300);
  const [expiresInSeconds, setExpiresInSeconds] = React.useState<number>(604_800);
  const [created, setCreated] = React.useState<PlacementToken>();
  const [copied, setCopied] = React.useState<"token" | "example">();
  const chosenZones = open.filter((layer) => zoneIds.includes(layer.id));
  const zoneTtlLimit = chosenZones.reduce((limit, layer) => Math.min(limit, layer.maxTtlSeconds), Number.POSITIVE_INFINITY);
  const offeredKinds = contentKinds.filter((kind) => chosenZones.some((layer) => layer.allowedKinds.includes(kind)));
  const ttlValid = Number.isInteger(maxTtlSeconds) && maxTtlSeconds >= 1 && maxTtlSeconds <= (Number.isFinite(zoneTtlLimit) ? zoneTtlLimit : maxTtlSeconds);
  const effectiveKinds = kinds.filter((kind) => offeredKinds.includes(kind));
  const issue = useMutation({
    mutationFn: async () => readApiResult(await api.POST("/nodes/{nodeId}/placement-tokens", {
      params: { path: { nodeId: node.id } },
      body: { name: name.trim(), zoneIds: chosenZones.map((layer) => layer.id), allowedKinds: effectiveKinds, maxTtlSeconds, expiresInSeconds },
    })),
    onSuccess: (token) => {
      setCreated(token);
      setCopied(undefined);
      setName("");
      void client.invalidateQueries({ queryKey: placementTokensKey(node.id) });
    },
  });
  const revoke = useMutation({
    mutationFn: async (tokenId: string) => expectApiSuccess(await api.DELETE("/nodes/{nodeId}/placement-tokens/{tokenId}", { params: { path: { nodeId: node.id, tokenId }, header: { "Idempotency-Key": crypto.randomUUID() } } }), "The credential could not be revoked."),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: placementTokensKey(node.id) });
      toast.success("Credential revoked.");
    },
  });
  const apiBase = typeof window === "undefined" ? controllerBaseUrl : new URL(controllerBaseUrl, window.location.origin).toString().replace(/\/$/, "");
  const example = created ? [
    `curl -X POST '${apiBase}/nodes/${created.nodeId}/zones/${created.zoneIds[0] ?? "ZONE"}/placements' \\`,
    `  -H 'Authorization: Bearer ${created.token}' \\`,
    `  -H 'Content-Type: application/json' -H "Idempotency-Key: $(uuidgen)" \\`,
    `  -d '{"content":{"kind":"${created.allowedKinds[0] ?? "text"}"${created.allowedKinds[0] === "web" ? `,"url":"https://example.com"` : created.allowedKinds[0] === "media" ? `,"mediaId":"MEDIA_ID"` : `,"text":"Hello"`}},"ttlSeconds":${Math.min(60, created.maxTtlSeconds)}}'`,
  ].join("\n") : "";
  const copy = (kind: "token" | "example", value: string) => void navigator.clipboard.writeText(value).then(() => setCopied(kind));
  const now = Date.now();

  return <Card><CardHeader><CardTitle>Agent credentials</CardTitle></CardHeader><CardContent className="space-y-4">
    <p className="text-sm text-muted-foreground">Give a script or agent a credential that can only post to chosen zones of {node.name}, with limited content types and display time. It cannot change assignments or anything else.</p>
    {canIssue && (open.length === 0
      ? <p className="text-sm text-muted-foreground">No zone of the assigned composition accepts temporary content.</p>
      : <form className="space-y-3" onSubmit={(event) => { event.preventDefault(); issue.mutate(); }}>
        <div className="grid gap-3 sm:grid-cols-[minmax(0,1fr)_10rem_10rem]">
          <label className="block text-sm font-medium">Name<input className={inputClass} required maxLength={200} placeholder="Doorbell announcer" value={name} onChange={(event) => setName(event.currentTarget.value)} /></label>
          <label className="block text-sm font-medium">Longest post (s)<input className={`${inputClass} tabular-nums`} type="number" min={1} max={Number.isFinite(zoneTtlLimit) ? zoneTtlLimit : undefined} step={1} value={Number.isFinite(maxTtlSeconds) ? maxTtlSeconds : ""} onChange={(event) => setMaxTtlSeconds(event.currentTarget.value === "" ? Number.NaN : Number(event.currentTarget.value))} aria-invalid={!ttlValid} /></label>
          <label className="block text-sm font-medium">Credential expires<select className={inputClass} value={expiresInSeconds} onChange={(event) => setExpiresInSeconds(Number(event.currentTarget.value))}>{tokenLifetimes.map(([seconds, label]) => <option key={seconds} value={seconds}>in {label}</option>)}</select></label>
        </div>
        <fieldset className="text-sm"><legend className="text-xs font-medium text-muted-foreground">Zones</legend><div className="mt-1 flex flex-wrap gap-3">
          {open.map((layer) => <label key={layer.id} className="inline-flex items-center gap-1.5"><input className="h-4 w-4 accent-primary" type="checkbox" checked={zoneIds.includes(layer.id)} onChange={(event) => { const checked = event.currentTarget.checked; setZoneIds((current) => checked ? [...current, layer.id] : current.filter((id) => id !== layer.id)); }} />{layer.name} <code className="font-mono text-xs text-muted-foreground">{layer.id}</code></label>)}
        </div></fieldset>
        <fieldset className="text-sm"><legend className="text-xs font-medium text-muted-foreground">Content types</legend><div className="mt-1 flex flex-wrap gap-3">
          {contentKinds.map((kind) => <label key={kind} className={`inline-flex items-center gap-1.5 ${offeredKinds.includes(kind) ? "" : "opacity-50"}`}><input className="h-4 w-4 accent-primary" type="checkbox" disabled={!offeredKinds.includes(kind)} checked={effectiveKinds.includes(kind)} onChange={(event) => { const checked = event.currentTarget.checked; setKinds((current) => checked ? [...current, kind] : current.filter((value) => value !== kind)); }} />{contentKindLabels[kind]}</label>)}
        </div></fieldset>
        {!ttlValid && chosenZones.length > 0 && <p className="text-xs text-destructive">Longest post must be 1 to {zoneTtlLimit} seconds (the shortest limit of the chosen zones).</p>}
        <Button type="submit" disabled={issue.isPending || !name.trim() || chosenZones.length === 0 || effectiveKinds.length === 0 || !ttlValid}>{issue.isPending ? "Creating…" : "Create credential"}</Button>
        {issue.isError && <p role="alert" className="text-sm text-destructive">{issue.error.message}</p>}
      </form>)}
    {created && <div role="status" className="space-y-3 rounded-md border border-status-warning/50 bg-status-warning/10 p-4">
      <p className="text-sm font-medium">Copy this credential now. It cannot be shown again.</p>
      <div className="flex gap-2"><input aria-label="Placement credential" readOnly value={created.token} className="h-9 min-w-0 flex-1 rounded-md border border-input bg-card px-3 font-mono text-xs" onFocus={(event) => event.currentTarget.select()} /><Button type="button" variant="secondary" onClick={() => copy("token", created.token)}>{copied === "token" ? "Copied" : "Copy"}</Button></div>
      <p className="text-xs text-muted-foreground">Zones {created.zoneIds.join(", ")} · {created.allowedKinds.map((kind) => contentKindLabels[kind as ContentKind] ?? kind).join(", ")} · up to {formatCountdown(created.maxTtlSeconds)} per post · expires <time dateTime={created.expiresAt}>{formatWhen(created.expiresAt)}</time></p>
      <details className="text-xs"><summary className="cursor-pointer text-muted-foreground">Example request</summary><pre className="mt-2 overflow-x-auto rounded bg-muted p-2 font-mono">{example}</pre><Button type="button" variant="secondary" size="sm" className="mt-2" onClick={() => copy("example", example)}>{copied === "example" ? "Copied" : "Copy example"}</Button></details>
      <Button type="button" variant="ghost" size="sm" onClick={() => setCreated(undefined)}>Done</Button>
    </div>}
    {tokens.isPending ? <Skeleton className="h-16 w-full" /> : tokens.isError ? <QueryError error={tokens.error} retry={() => void tokens.refetch()} /> : <TanStackDataTable
      caption="Agent credentials"
      rows={[...tokens.data.items].sort((a, b) => b.createdAt.localeCompare(a.createdAt))}
      rowKey={(token) => token.id}
      empty={<EmptyState title="No agent credentials" description="Credentials you create for this screen appear here until they are revoked or expire." />}
      columns={[
        { key: "name", header: "Name", render: (token) => <span className="font-medium">{token.name}</span> },
        { key: "scope", header: "Can post", render: (token) => <span className="text-xs">{token.zoneIds.join(", ")} · {token.allowedKinds.join(", ")} · ≤{formatCountdown(token.maxTtlSeconds)}</span> },
        { key: "expires", header: "Expires", render: (token) => <time dateTime={token.expiresAt}>{formatWhen(token.expiresAt)}</time> },
        { key: "state", header: "State", render: (token) => token.revoked ? <StatusBadge tone="neutral">Revoked</StatusBadge> : Date.parse(token.expiresAt) <= now ? <StatusBadge tone="neutral">Expired</StatusBadge> : <StatusBadge tone="success">Active</StatusBadge> },
        { key: "actions", header: "", render: (token) => canRevoke && !token.revoked && Date.parse(token.expiresAt) > now ? <Button type="button" variant="ghost" size="sm" disabled={revoke.isPending} onClick={() => { if (window.confirm(`Revoke “${token.name}”? Anything using it stops working immediately.`)) revoke.mutate(token.id); }}>Revoke</Button> : null },
      ]}
    />}
    {revoke.isError && <p role="alert" className="text-sm text-destructive">{revoke.error.message}</p>}
  </CardContent></Card>;
}

/** Live zones of the screen's assigned composition: what each zone shows now, temporary posts with expiry, and agent credentials. */
export function ZonesPanel({ node }: { node: Node }) {
  const auth = useAuth();
  const client = useQueryClient();
  const toast = useToast();
  const canWrite = hasScope(auth.operator, "assignment_write");
  const canIssue = canWrite || hasScope(auth.operator, "security_admin");
  const assignment = useQuery({ queryKey: queryKeys.nodeAssignment(node.id), queryFn: () => getOptionalAssignment(node.id) });
  const compositionId = assignment.data?.compositionId;
  const releaseId = assignment.data?.releaseId;
  const layout = useQuery({ queryKey: ["controller", "release-composition", releaseId], queryFn: () => getAssignedLayout(releaseId!), enabled: Boolean(compositionId && releaseId), staleTime: Infinity });
  // The latest definition only names and links the composition; zones come from the signed release the screen runs.
  const composition = useQuery({ queryKey: compositionKeys.detail(compositionId ?? ""), queryFn: () => getComposition(compositionId!), enabled: Boolean(compositionId) });
  const placements = useQuery({ queryKey: placementKey(node.id), queryFn: () => getPlacements(node.id), enabled: Boolean(compositionId), refetchInterval: 5_000 });
  const now = useNow(1_000);
  const [selectedId, setSelectedId] = React.useState<string>();

  const clearOne = useMutation({
    mutationFn: async (placementId: string) => expectApiSuccess(await api.DELETE("/nodes/{nodeId}/placements/{placementId}", { params: { path: { nodeId: node.id, placementId }, header: { "Idempotency-Key": crypto.randomUUID() } } }), "The placement could not be cleared."),
    onSuccess: () => { void client.invalidateQueries({ queryKey: placementKey(node.id) }); toast.success("Cleared."); },
  });
  const clearAll = useMutation({
    mutationFn: async () => expectApiSuccess(await api.DELETE("/nodes/{nodeId}/placements", { params: { path: { nodeId: node.id }, header: { "Idempotency-Key": crypto.randomUUID() } } }), "The placements could not be cleared."),
    onSuccess: () => { void client.invalidateQueries({ queryKey: placementKey(node.id) }); toast.success("All temporary content cleared."); },
  });

  if (assignment.isPending) return <LoadingCard />;
  if (assignment.isError) return <QueryError error={assignment.error} retry={() => void assignment.refetch()} />;
  if (!compositionId) return <EmptyState title="No composition assigned" description="Zones and temporary content are available when this screen shows a composition." action={<Button asChild><Link to="/screens/$nodeId/assignment" params={{ nodeId: node.id }}>Choose a composition</Link></Button>} />;
  if (!releaseId) return <EmptyState title="Composition not published yet" description="The controller has not published a release for this assignment. Reassign the composition to publish it." />;
  if (layout.isPending) return <LoadingCard />;
  if (layout.isError) return <QueryError error={layout.error} retry={() => void layout.refetch()} />;
  if (!layout.data) return <EmptyState title="Assigned release has no composition" description="The screen's current release does not contain a composition layout. Reassign the composition to publish it." />;

  const definition = layout.data;
  const latest = composition.data?.composition;
  const name = latest?.name ?? "Composition";
  const offsetMs = placements.data?.offsetMs ?? 0;
  const snapshot = placements.data?.snapshot;
  const active: Placement[] = (snapshot?.placements ?? []).filter((placement) => secondsRemaining(placement.expiresAt, now, offsetMs) > 0);
  const byZone = new Map(active.map((placement) => [placement.zoneId, placement]));
  const overrides = new Map(active.map((placement) => [placement.zoneId, placement.content]));
  const ordered = [...definition.layers].sort((a, b) => b.zIndex - a.zIndex);

  return <div className="space-y-5">
    <div className="grid items-start gap-5 xl:grid-cols-[minmax(0,1.2fr)_minmax(0,1fr)]">
      <Card><CardHeader><CardTitle>Live layout</CardTitle></CardHeader><CardContent className="space-y-3">
        <CompositionPreview width={definition.width} height={definition.height} layers={definition.layers} overrides={overrides} selectedId={selectedId} onSelect={setSelectedId} label={`${name} as assigned, with current temporary content`} />
        <p className="text-xs text-muted-foreground">
          <Link className="font-medium text-primary hover:underline" to="/library/compositions/$compositionId" params={{ compositionId: definition.id }}>{name}</Link> · {definition.width}×{definition.height} · the layout in this screen's signed release{releaseId && <> (<Link className="text-primary hover:underline" to="/releases/$releaseId" params={{ releaseId }}>{shortId(releaseId)}</Link>)</>}. Zones marked “live” show temporary content.
        </p>
        {placements.isError && <QueryError error={placements.error} retry={() => void placements.refetch()} />}
      </CardContent></Card>
      <Card><CardHeader><CardTitle>Showing now</CardTitle></CardHeader><CardContent className="space-y-3">
        {placements.isPending ? <Skeleton className="h-16 w-full" /> : active.length === 0 ? <p className="text-sm text-muted-foreground">Every zone shows its default content.</p> : <ul className="space-y-2" aria-label="Active temporary content">{active.map((placement) => {
          const layer = definition.layers.find((item) => item.id === placement.zoneId);
          return <li key={placement.id} className="flex flex-wrap items-start gap-3 rounded-md border border-border p-3 text-sm">
            <div className="min-w-0 flex-1">
              <p className="font-medium">{layer?.name ?? placement.zoneId} <code className="font-mono text-xs text-muted-foreground">{placement.zoneId}</code></p>
              <PlacementSummary content={placement.content} />
              <p className="text-xs text-muted-foreground">By {placement.createdBy} · posted {formatWhen(placement.createdAt)} · ends <time dateTime={placement.expiresAt}>{formatWhen(placement.expiresAt)}</time></p>
            </div>
            <StatusBadge tone="info">{formatCountdown(secondsRemaining(placement.expiresAt, now, offsetMs))}</StatusBadge>
            {canWrite && <Button type="button" variant="secondary" size="sm" disabled={clearOne.isPending} onClick={() => clearOne.mutate(placement.id)}>Clear</Button>}
          </li>;
        })}</ul>}
        {canWrite && active.length > 0 && <Button type="button" variant="danger" size="sm" disabled={clearAll.isPending} onClick={() => { if (window.confirm(`Clear all temporary content on ${node.name}?`)) clearAll.mutate(); }}>{clearAll.isPending ? "Clearing…" : "Clear all"}</Button>}
        {(clearOne.error ?? clearAll.error) instanceof Error && <p role="alert" className="text-sm text-destructive">{placementErrorMessage(clearOne.error ?? clearAll.error)}</p>}
      </CardContent></Card>
    </div>
    <Card><CardHeader><CardTitle>Zones</CardTitle></CardHeader><CardContent>
      <ul className="space-y-3" aria-label="Composition zones">{ordered.map((layer) => {
        const placement = byZone.get(layer.id);
        return <li key={layer.id} className={`space-y-3 rounded-lg border p-3 ${layer.id === selectedId ? "border-primary" : "border-border"}`} onFocus={() => setSelectedId(layer.id)}>
          <div className="flex flex-wrap items-center gap-2 text-sm">
            <span className="font-medium">{layer.name}</span>
            <code className="font-mono text-xs text-muted-foreground">{layer.id}</code>
            <span className="text-xs tabular-nums text-muted-foreground">{layer.width}×{layer.height} at {layer.x},{layer.y} · z{layer.zIndex}</span>
            {layer.allowPlacements ? <StatusBadge tone="success">Open · {layer.allowedKinds.map((kind) => contentKindLabels[kind]).join(", ")} · ≤{formatCountdown(layer.maxTtlSeconds)}</StatusBadge> : <StatusBadge tone="neutral">Fixed</StatusBadge>}
            {placement && <StatusBadge tone="info">Live · {formatCountdown(secondsRemaining(placement.expiresAt, now, offsetMs))}</StatusBadge>}
          </div>
          <p className="text-xs text-muted-foreground">Default: {contentSummary(layer.content)}</p>
          {layer.allowPlacements && canWrite && <PlacementForm nodeId={node.id} layer={layer} />}
        </li>;
      })}</ul>
    </CardContent></Card>
    <PlacementTokensCard node={node} layers={definition.layers} canIssue={canIssue} canRevoke={canWrite} />
  </div>;
}
