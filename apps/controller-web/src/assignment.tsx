import * as React from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import type { components } from "@cuelight/api-client";
import { Button, Card, CardContent, CardHeader, CardTitle, ErrorState, useToast } from "@cuelight/controller-ui";
import { api, readApiResult } from "./api";
import { getNode, getOptionalAssignment, queryKeys } from "./kit";
import { MediaTargetField, mediaKindLabel } from "./components/MediaPicker";
import { CompositionField } from "./components/CompositionField";
import type { Composition } from "./composition-model";

type Media = components["schemas"]["Media"];
type Assignment = components["schemas"]["Assignment"];
export interface RemoteChoice { remoteInput: boolean; showQR: boolean }

/** The screen's current phone-remote settings, which a reassignment keeps unless the operator changes them. */
export function currentRemote(assignment: Assignment | null | undefined): RemoteChoice {
  const remoteInput = assignment?.remoteInput ?? false;
  return { remoteInput, showQR: remoteInput && (assignment?.showQr ?? false) };
}

/** Assignment body remote fields: omitted unless changed, so the server keeps the screen's settings even if they changed since the form loaded. */
export function remoteBody(changed: RemoteChoice | undefined): { remoteInput?: boolean; showQr?: boolean } {
  return changed ? { remoteInput: changed.remoteInput, showQr: changed.remoteInput && changed.showQR } : {};
}
export type DeliveryChoice = "" | "stream" | "cache_then_play";
/** What an assignment or profile row presents: one media item or one composition. Playlists are assigned from their own pages. */
export type TargetKind = "media" | "composition";

export interface NodeAssignmentComposerProps {
  fixedNodeId?: string;
  /** Media shown by a detail page; the composer then only asks for the screen. */
  fixedMedia?: Media;
  /** Composition shown by a detail page; the composer then only asks for the screen. */
  fixedComposition?: Composition;
  title?: string;
}

export const fieldClass = "mt-1.5 h-10 w-full rounded-md border border-input bg-card px-3 text-sm font-normal";

async function nodes() {
  return readApiResult(await api.GET("/nodes", { params: { query: { limit: 100, sort: "name", order: "asc" } } }));
}

/** Segmented choice between assigning media and assigning a composition. */
export function TargetKindField({ value, onChange, disabled }: { value: TargetKind; onChange: (value: TargetKind) => void; disabled?: boolean }) {
  return <div role="radiogroup" aria-label="Content type" className="inline-flex rounded-md border border-input p-0.5">
    {(["media", "composition"] as const).map((kind) => <button key={kind} type="button" role="radio" aria-checked={value === kind} disabled={disabled} onClick={() => onChange(kind)} className={`h-8 rounded px-3 text-[13px] font-medium ${value === kind ? "bg-primary text-primary-foreground" : "text-muted-foreground hover:bg-accent hover:text-foreground"}`}>{kind === "media" ? "Media" : "Composition"}</button>)}
  </div>;
}

/** Delivery is only a choice for files; web pages always stream. */
export function DeliveryField({ media, value, onChange, disabled, label = "Delivery" }: { media?: Pick<Media, "kind">; value: DeliveryChoice; onChange: (value: DeliveryChoice) => void; disabled?: boolean; label?: string }) {
  if (media?.kind === "web") return null;
  return <label className="block text-sm font-medium">{label}<select className={fieldClass} value={value} disabled={disabled} onChange={(event) => onChange(event.currentTarget.value as DeliveryChoice)}>
    <option value="">Automatic</option>
    <option value="stream">Stream</option>
    <option value="cache_then_play">Cache then play</option>
  </select></label>;
}

export function NodeAssignmentComposer({ fixedNodeId, fixedMedia, fixedComposition, title }: NodeAssignmentComposerProps) {
  const client = useQueryClient();
  const toast = useToast();
  const nodeQuery = useQuery({ queryKey: ["assignment-composer", "nodes"], queryFn: nodes });
  const [nodeId, setNodeId] = React.useState(fixedNodeId ?? "");
  const [targetKind, setTargetKind] = React.useState<TargetKind>(fixedComposition ? "composition" : "media");
  const [picked, setPicked] = React.useState<Media | undefined>(undefined);
  const [pickedComposition, setPickedComposition] = React.useState<Composition | undefined>(undefined);
  const [deliveryMode, setDeliveryMode] = React.useState<DeliveryChoice>("");
  const [changedRemote, setChangedRemote] = React.useState<RemoteChoice & { nodeId: string }>();
  React.useEffect(() => { if (fixedNodeId) setNodeId(fixedNodeId); }, [fixedNodeId]);
  const fixed = Boolean(fixedMedia || fixedComposition);
  const kind: TargetKind = fixedComposition ? "composition" : fixedMedia ? "media" : targetKind;
  const media = kind === "media" ? fixedMedia ?? picked : undefined;
  const composition = kind === "composition" ? fixedComposition ?? pickedComposition : undefined;
  const currentQuery = useQuery({ queryKey: queryKeys.nodeAssignment(nodeId), queryFn: () => getOptionalAssignment(nodeId), enabled: nodeId !== "" });
  const selected = useQuery({ queryKey: queryKeys.node(nodeId), queryFn: () => getNode(nodeId), enabled: nodeId !== "" });
  const edited = changedRemote?.nodeId === nodeId ? changedRemote : undefined;
  const remote = edited ?? currentRemote(currentQuery.data);
  const remoteLoading = nodeId !== "" && currentQuery.isPending;

  const mutation = useMutation({
    mutationFn: async () => {
      const node = selected.data;
      if (!nodeId || !node || (!media && !composition)) throw new Error("Choose both content and a screen.");
      const target = composition
        ? { compositionId: composition.id }
        : { mediaId: media!.id, deliveryMode: media!.kind === "web" || !deliveryMode ? undefined : deliveryMode };
      return readApiResult(await api.PUT("/nodes/{nodeId}/assignment", {
        params: { path: { nodeId }, header: { "If-Match": "*", "Idempotency-Key": crypto.randomUUID() } },
        body: { ...target, expectedGeneration: node.desiredGeneration ?? 0, expectedChoiceRevision: node.choiceRevision, ...remoteBody(edited) },
      }));
    },
    onSettled: () => { void client.invalidateQueries({ queryKey: queryKeys.node(nodeId) }); },
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ["controller", "node-assignment", nodeId] });
      void client.invalidateQueries({ queryKey: ["controller", "node-status", nodeId] });
      void client.invalidateQueries({ queryKey: ["controller", "node-expected", nodeId] });
      void client.invalidateQueries({ queryKey: ["controller", "node-placements", nodeId] });
      void client.invalidateQueries({ queryKey: ["assignment-composer", "nodes"] });
      void client.invalidateQueries({ queryKey: ["profiles"] });
      toast.success("Assignment updated.");
    },
  });
  const remoteDisabled = nodeId === "" || remoteLoading || mutation.isPending;

  const pending = nodeQuery.isPending;
  return <Card className="w-full">{title && <CardHeader><CardTitle>{title}</CardTitle></CardHeader>}<CardContent className={title ? "space-y-5" : "space-y-5 pt-5"}>
    {nodeQuery.error instanceof Error && <ErrorState title="Assignment options unavailable" description={nodeQuery.error.message} onRetry={() => void nodeQuery.refetch()} />}
    {selected.error instanceof Error && <ErrorState title="Screen unavailable" description={selected.error.message} onRetry={() => void selected.refetch()} />}
    {fixedMedia && <p className="text-sm text-muted-foreground">{mediaKindLabel(fixedMedia)}: <strong className="text-foreground">{fixedMedia.title}</strong></p>}
    {fixedComposition && <p className="text-sm text-muted-foreground">Composition: <strong className="text-foreground">{fixedComposition.name}</strong></p>}
    {!fixed && <TargetKindField value={targetKind} onChange={setTargetKind} disabled={mutation.isPending} />}
    {!fixed && (targetKind === "media"
      ? <MediaTargetField label="Content" value={picked?.id} onChange={setPicked} disabled={mutation.isPending} />
      : <CompositionField value={pickedComposition?.id} onChange={setPickedComposition} disabled={mutation.isPending} />)}
    {!fixedNodeId && <label className="block text-sm font-medium">Screen<select className={fieldClass} value={nodeId} onChange={(event) => setNodeId(event.currentTarget.value)} disabled={pending}><option value="">Choose a screen</option>{nodeQuery.data?.items.map((node) => <option key={node.id} value={node.id}>{node.name}</option>)}</select></label>}
    {kind === "media" && <DeliveryField media={media} value={deliveryMode} onChange={setDeliveryMode} disabled={mutation.isPending} />}
    {kind === "composition" && <p className="text-xs text-muted-foreground">Compositions play on browser and desktop screens. Appliance screens reject them.</p>}
    <div className="space-y-3 border-t border-border pt-4">
      <label className="flex items-center gap-2 text-sm"><input className="h-4 w-4 accent-primary" type="checkbox" checked={remote.remoteInput} disabled={remoteDisabled} onChange={(event) => { const remoteInput = event.currentTarget.checked; setChangedRemote({ nodeId, remoteInput, showQR: remoteInput && remote.showQR }); }} />Allow remote control</label>
      {remote.remoteInput && <label className="flex items-center gap-2 pl-6 text-sm text-muted-foreground"><input className="h-4 w-4 accent-primary" type="checkbox" checked={remote.showQR} disabled={remoteDisabled} onChange={(event) => setChangedRemote({ nodeId, remoteInput: true, showQR: event.currentTarget.checked })} />Show a remote-control QR code on the screen</label>}
      {remoteLoading && <p className="text-sm text-muted-foreground">Loading this screen's remote settings…</p>}
      {currentQuery.isError && !edited && <p className="text-sm text-muted-foreground">This screen's remote settings could not be loaded; they stay as they are unless you change them.</p>}
    </div>
    {mutation.error instanceof Error && <p role="alert" className="text-sm text-destructive">{mutation.error.message}</p>}
    <Button onClick={() => mutation.mutate()} disabled={pending || mutation.isPending || !selected.data || (!media && !composition)}>{mutation.isPending ? "Assigning…" : "Assign to screen"}</Button>
  </CardContent></Card>;
}
