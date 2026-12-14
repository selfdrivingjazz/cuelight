import * as React from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { Button, Card, CardContent, CardHeader, CardTitle, EmptyState, PageFrame, PageHeader, TanStackDataTable, TechnicalDetails, useToast } from "@cuelight/controller-ui";
import { api, ApiRequestError, expectApiSuccess, readApiResult } from "./api";
import { useAuth } from "./auth";
import { NodeAssignmentComposer, fieldClass } from "./assignment";
import { compositionKeys, listCompositions } from "./components/CompositionField";
import { CompositionPreview, ContentFields, ContentKindSelect, inputClass } from "./composition-editor";
import {
  compositionInput,
  compositionLimits,
  compositionProblems,
  compositionTemplates,
  contentKindLabels,
  contentKinds,
  contentSummary,
  defaultContent,
  newLayer,
  templateComposition,
  isAllowedWebUrl,
  uniqueLayerId,
  type Composition,
  type CompositionInput,
  type CompositionLayer,
  type CompositionTemplate,
  type ContentKind,
} from "./composition-model";
import { QueryError, RoutePending, formatWhen, hasScope } from "./kit";

export async function getComposition(compositionId: string): Promise<{ composition: Composition; etag: string }> {
  const result = await api.GET("/compositions/{compositionId}", { params: { path: { compositionId } } });
  const composition = readApiResult(result);
  return { composition, etag: result.response.headers.get("ETag") ?? `"v${composition.version}"` };
}

function mutationMessage(error: unknown, deleting: boolean): string {
  if (error instanceof ApiRequestError && error.status === 412) return "This composition changed elsewhere. Reload to see the latest version.";
  if (deleting && error instanceof ApiRequestError && error.status === 409) return `${error.message} Reassign those screens or edit those profiles first.`;
  return error instanceof Error ? error.message : "The composition could not be saved.";
}

export function CompositionsPage() {
  const auth = useAuth();
  const navigate = useNavigate();
  const client = useQueryClient();
  const canWrite = hasScope(auth.operator, "media_write");
  const list = useQuery({ queryKey: compositionKeys.list, queryFn: listCompositions });
  const [creating, setCreating] = React.useState(false);
  const [name, setName] = React.useState("");
  const [template, setTemplate] = React.useState<CompositionTemplate>("base-banner");
  const [baseUrl, setBaseUrl] = React.useState("");
  const baseUrlInvalid = template === "base-banner" && baseUrl.trim() !== "" && !isAllowedWebUrl(baseUrl.trim());
  const create = useMutation({
    mutationFn: async () => readApiResult(await api.POST("/compositions", { params: { header: { "Idempotency-Key": crypto.randomUUID() } }, body: templateComposition(template, name.trim(), template === "base-banner" ? baseUrl : "") })),
    onSuccess: (composition) => {
      void client.invalidateQueries({ queryKey: compositionKeys.all });
      void navigate({ to: "/library/compositions/$compositionId", params: { compositionId: composition.id } });
    },
  });

  return <PageFrame>
    <PageHeader title="Compositions" description="Reusable screen layouts: a canvas divided into zones, each with default content and its own rules for temporary text, media, or pages.">
      {canWrite && <Button type="button" variant={creating ? "secondary" : "primary"} aria-expanded={creating} aria-controls="new-composition-form" onClick={() => setCreating((value) => !value)}>{creating ? "Cancel" : "New composition"}</Button>}
    </PageHeader>
    {creating && canWrite && <Card id="new-composition-form"><CardContent className="pt-5"><form className="grid gap-4 sm:grid-cols-2 sm:items-end" onSubmit={(event) => { event.preventDefault(); create.mutate(); }}>
      <label className="block text-sm font-medium">Name<input className={fieldClass} required maxLength={compositionLimits.maxNameLength} value={name} onChange={(event) => setName(event.currentTarget.value)} placeholder="Lobby with banner" /></label>
      <label className="block text-sm font-medium">Start from<select className={fieldClass} value={template} onChange={(event) => setTemplate(event.currentTarget.value as CompositionTemplate)}>
        {(Object.keys(compositionTemplates) as CompositionTemplate[]).map((key) => <option key={key} value={key}>{compositionTemplates[key].label}</option>)}
      </select></label>
      {template === "base-banner" && <label className="block text-sm font-medium sm:col-span-2">Base page URL <span className="font-normal text-muted-foreground">(optional)</span><input className={fieldClass} type="url" inputMode="url" placeholder="https://skylight.local/stream" value={baseUrl} onChange={(event) => setBaseUrl(event.currentTarget.value)} aria-invalid={baseUrlInvalid} />{baseUrlInvalid && <span className="mt-1 block text-xs font-normal text-destructive">Use an http(s) URL without a username or password.</span>}</label>}
      <p className="text-xs text-muted-foreground sm:col-span-2">{compositionTemplates[template].description} You can change the canvas, zones, and content after creating it.</p>
      <div className="sm:col-span-2"><Button type="submit" disabled={create.isPending || !name.trim() || baseUrlInvalid}>{create.isPending ? "Creating…" : "Create composition"}</Button></div>
      {create.error instanceof Error && <p role="alert" className="text-sm text-destructive sm:col-span-2">{create.error.message}</p>}
    </form></CardContent></Card>}
    {list.isPending ? <RoutePending /> : list.isError ? <QueryError error={list.error} retry={() => void list.refetch()} /> : <TanStackDataTable
      caption="Compositions"
      rows={list.data.items}
      rowKey={(composition) => composition.id}
      empty={<EmptyState title="No compositions" description={canWrite ? "Create a composition to combine a persistent page with zones for temporary content." : "No compositions have been created."} />}
      columns={[
        { key: "preview", header: "Layout", render: (composition) => <div className="w-32"><CompositionPreview width={composition.width} height={composition.height} layers={composition.layers} label={`${composition.name} layout`} /></div> },
        { key: "name", header: "Name", render: (composition) => <span className="block min-w-0"><Link className="font-medium text-primary hover:underline" to="/library/compositions/$compositionId" params={{ compositionId: composition.id }}>{composition.name}</Link>{composition.description && <span className="block truncate text-xs text-muted-foreground">{composition.description}</span>}</span> },
        { key: "canvas", header: "Canvas", render: (composition) => <span className="tabular-nums">{composition.width}×{composition.height}</span> },
        { key: "zones", header: "Zones", render: (composition) => <span className="tabular-nums">{composition.layers.length} · {composition.layers.filter((layer) => layer.allowPlacements).length} open</span> },
        { key: "updated", header: "Updated", render: (composition) => formatWhen(composition.updatedAt) },
      ]}
    />}
  </PageFrame>;
}

function draftFrom(composition: Composition): CompositionInput {
  return { name: composition.name, description: composition.description ?? "", width: composition.width, height: composition.height, layers: composition.layers.map((layer) => ({ ...layer, content: layer.content ? { ...layer.content } : undefined, allowedKinds: [...layer.allowedKinds] })) };
}

function NumberField({ label, value, onChange, disabled, min, max }: { label: string; value: number; onChange: (value: number) => void; disabled?: boolean; min?: number; max?: number }) {
  return <label className="block text-xs font-medium text-muted-foreground">{label}<input className={`${inputClass} tabular-nums text-foreground`} type="number" step={1} min={min} max={max} value={Number.isFinite(value) ? value : ""} disabled={disabled} onChange={(event) => onChange(event.currentTarget.value === "" ? Number.NaN : Number(event.currentTarget.value))} /></label>;
}

function LayerEditor({ layer, index, count, savedIds, canvas, disabled, onChange, onMove, onRemove, onDuplicate, selected, onSelect }: {
  layer: CompositionLayer;
  index: number;
  count: number;
  savedIds: ReadonlySet<string>;
  canvas: { width: number; height: number };
  disabled: boolean;
  selected: boolean;
  onChange: (patch: Partial<CompositionLayer>) => void;
  onMove: (delta: -1 | 1) => void;
  onRemove: () => void;
  onDuplicate: () => void;
  onSelect: () => void;
}) {
  const saved = savedIds.has(layer.id);
  const toggleKind = (kind: ContentKind, on: boolean) => onChange({ allowedKinds: on ? [...layer.allowedKinds, kind] : layer.allowedKinds.filter((value) => value !== kind) });
  return <li className={`space-y-3 rounded-lg border p-3 ${selected ? "border-primary" : "border-border"}`} aria-label={`Zone ${layer.name || layer.id}`} onFocus={onSelect}>
    <div className="flex flex-wrap items-end gap-3">
      <label className="block min-w-40 flex-1 text-sm font-medium">Zone name<input className={inputClass} maxLength={compositionLimits.maxLayerNameLength} value={layer.name} disabled={disabled} onChange={(event) => onChange({ name: event.currentTarget.value })} /></label>
      <label className="block w-44 text-sm font-medium">ID{saved
        ? <input className={`${inputClass} font-mono`} readOnly value={layer.id} title="Saved zone IDs are stable so placements and agent credentials keep working." />
        : <input className={`${inputClass} font-mono`} maxLength={compositionLimits.maxLayerIdLength} value={layer.id} disabled={disabled} onChange={(event) => onChange({ id: event.currentTarget.value })} />}</label>
      <div className="ml-auto flex flex-wrap gap-1">
        <Button type="button" variant="ghost" size="sm" disabled={disabled || index === 0} aria-label={`Move ${layer.name || layer.id} up`} onClick={() => onMove(-1)}>↑</Button>
        <Button type="button" variant="ghost" size="sm" disabled={disabled || index === count - 1} aria-label={`Move ${layer.name || layer.id} down`} onClick={() => onMove(1)}>↓</Button>
        <Button type="button" variant="ghost" size="sm" disabled={disabled || count >= compositionLimits.maxLayers} onClick={onDuplicate}>Duplicate</Button>
        <Button type="button" variant="ghost" size="sm" disabled={disabled || count <= compositionLimits.minLayers} onClick={onRemove}>Remove</Button>
      </div>
    </div>
    <div className="grid grid-cols-2 gap-3 sm:grid-cols-5">
      <NumberField label="X" value={layer.x} min={0} max={canvas.width} disabled={disabled} onChange={(x) => onChange({ x })} />
      <NumberField label="Y" value={layer.y} min={0} max={canvas.height} disabled={disabled} onChange={(y) => onChange({ y })} />
      <NumberField label="Width" value={layer.width} min={1} max={canvas.width} disabled={disabled} onChange={(width) => onChange({ width })} />
      <NumberField label="Height" value={layer.height} min={1} max={canvas.height} disabled={disabled} onChange={(height) => onChange({ height })} />
      <NumberField label="Stacking (z)" value={layer.zIndex} disabled={disabled} onChange={(zIndex) => onChange({ zIndex })} />
    </div>
    <div className="flex flex-wrap gap-1.5 text-xs">
      <span className="self-center text-muted-foreground">Quick size:</span>
      <Button type="button" variant="secondary" size="sm" disabled={disabled} onClick={() => onChange({ x: 0, y: 0, width: canvas.width, height: canvas.height })}>Full canvas</Button>
      <Button type="button" variant="secondary" size="sm" disabled={disabled} onClick={() => { const height = Math.round(canvas.height / 5); onChange({ x: 0, y: canvas.height - height, width: canvas.width, height }); }}>Bottom fifth</Button>
      <Button type="button" variant="secondary" size="sm" disabled={disabled} onClick={() => { const height = Math.round(canvas.height / 5); onChange({ x: 0, y: 0, width: canvas.width, height }); }}>Top fifth</Button>
      <Button type="button" variant="secondary" size="sm" disabled={disabled} onClick={() => { const width = Math.round(canvas.width / 3); onChange({ x: canvas.width - width, y: 0, width, height: canvas.height }); }}>Right third</Button>
    </div>
    <div className="space-y-3 border-t border-border pt-3">
      <ContentKindSelect label="Default content" allowNone value={layer.content?.kind ?? ""} kinds={contentKinds} disabled={disabled} onChange={(kind) => onChange({ content: kind ? (layer.content?.kind === kind ? layer.content : defaultContent(kind)) : undefined })} />
      {layer.content && <ContentFields idPrefix={`layer-${index}`} content={layer.content} disabled={disabled} onChange={(content) => onChange({ content })} />}
    </div>
    <div className="space-y-3 border-t border-border pt-3">
      <label className="inline-flex items-center gap-2 text-sm font-medium"><input className="h-4 w-4 accent-primary" type="checkbox" checked={layer.allowPlacements} disabled={disabled} onChange={(event) => onChange({ allowPlacements: event.currentTarget.checked, allowedKinds: event.currentTarget.checked && !layer.allowedKinds.length ? [...contentKinds] : layer.allowedKinds })} />Accept temporary content</label>
      {layer.allowPlacements && <div className="flex flex-wrap items-end gap-4 pl-6">
        <fieldset className="text-sm"><legend className="text-xs font-medium text-muted-foreground">Allowed types</legend><div className="mt-1 flex flex-wrap gap-3">
          {contentKinds.map((kind) => <label key={kind} className="inline-flex items-center gap-1.5"><input className="h-4 w-4 accent-primary" type="checkbox" checked={layer.allowedKinds.includes(kind)} disabled={disabled} onChange={(event) => toggleKind(kind, event.currentTarget.checked)} />{contentKindLabels[kind]}</label>)}
        </div></fieldset>
        <div className="w-40"><NumberField label="Longest time (seconds)" value={layer.maxTtlSeconds} min={1} max={compositionLimits.maxTtlSeconds} disabled={disabled} onChange={(maxTtlSeconds) => onChange({ maxTtlSeconds })} /></div>
      </div>}
    </div>
  </li>;
}

export function CompositionDetailPage({ compositionId }: { compositionId: string }) {
  const auth = useAuth();
  const toast = useToast();
  const navigate = useNavigate();
  const client = useQueryClient();
  const canWrite = hasScope(auth.operator, "media_write");
  const canAssign = hasScope(auth.operator, "assignment_write");
  const query = useQuery({ queryKey: compositionKeys.detail(compositionId), queryFn: () => getComposition(compositionId) });
  const [draft, setDraft] = React.useState<CompositionInput>();
  const [selectedId, setSelectedId] = React.useState<string>();
  const loaded = query.data?.composition;
  React.useEffect(() => {
    if (!loaded) return;
    setDraft(draftFrom(loaded));
    // Refetches return equal data; only a new version (save, edit elsewhere) replaces the draft.
  }, [loaded?.id, loaded?.version]);

  const save = useMutation({
    mutationFn: async (input: CompositionInput) => {
      const result = await api.PATCH("/compositions/{compositionId}", { params: { path: { compositionId }, header: { "If-Match": query.data!.etag } }, body: input });
      const composition = readApiResult(result);
      return { composition, etag: result.response.headers.get("ETag") ?? `"v${composition.version}"` };
    },
    onSuccess: (updated) => {
      client.setQueryData(compositionKeys.detail(compositionId), updated);
      void client.invalidateQueries({ queryKey: compositionKeys.list });
      toast.success("Composition saved. Reassign screens showing it to publish the change.");
    },
  });
  const remove = useMutation({
    mutationFn: async () => {
      expectApiSuccess(await api.DELETE("/compositions/{compositionId}", { params: { path: { compositionId } } }), "The composition could not be deleted.");
    },
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: compositionKeys.all });
      toast.success("Composition deleted.");
      void navigate({ to: "/library/compositions" });
    },
  });

  if (query.isPending || (query.isSuccess && !draft)) return <RoutePending />;
  if (query.isError) return <PageFrame><PageHeader title="Composition" /><QueryError error={query.error} retry={() => void query.refetch()} /></PageFrame>;
  const composition = query.data.composition;
  const current = draft!;
  const input = compositionInput(current);
  const dirty = JSON.stringify(input) !== JSON.stringify(compositionInput(draftFrom(composition)));
  const problems = compositionProblems(current);
  const savedIds = new Set(composition.layers.map((layer) => layer.id));
  const disabled = !canWrite || save.isPending;
  const selected = current.layers.find((layer) => layer.id === selectedId)?.id;
  const update = (index: number, patch: Partial<CompositionLayer>) => {
    if (patch.id !== undefined && selectedId === current.layers[index]?.id) setSelectedId(patch.id);
    setDraft({ ...current, layers: current.layers.map((layer, position) => position === index ? { ...layer, ...patch } : layer) });
  };
  const move = (index: number, delta: -1 | 1) => {
    const layers = [...current.layers];
    const [moved] = layers.splice(index, 1);
    layers.splice(index + delta, 0, moved!);
    setDraft({ ...current, layers });
  };
  const add = () => {
    const layer = newLayer(current);
    setDraft({ ...current, layers: [...current.layers, layer] });
    setSelectedId(layer.id);
  };
  const duplicate = (index: number) => {
    const source = current.layers[index]!;
    const name = `${source.name} copy`;
    const copy = { ...source, id: uniqueLayerId(name, current.layers.map((layer) => layer.id)), name, zIndex: source.zIndex + 1, allowedKinds: [...source.allowedKinds], content: source.content ? { ...source.content } : undefined };
    setDraft({ ...current, layers: [...current.layers.slice(0, index + 1), copy, ...current.layers.slice(index + 1)] });
    setSelectedId(copy.id);
  };
  const mutationError = save.error ?? remove.error;

  return <PageFrame>
    <PageHeader eyebrow="Composition" title={composition.name} description={composition.description || undefined} meta={<span className="text-sm text-muted-foreground">{composition.width}×{composition.height} · {composition.layers.length} {composition.layers.length === 1 ? "zone" : "zones"} · v{composition.version} · updated {formatWhen(composition.updatedAt)}</span>} />
    <div className="grid items-start gap-5 xl:grid-cols-[minmax(0,1.25fr)_minmax(0,1fr)]">
      <div className="space-y-5">
        <Card><CardHeader><CardTitle>Canvas</CardTitle></CardHeader><CardContent className="space-y-4">
          <div className="grid gap-3 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.5fr)]">
            <label className="block text-sm font-medium">Name<input className={inputClass} required maxLength={compositionLimits.maxNameLength} value={current.name} disabled={disabled} onChange={(event) => setDraft({ ...current, name: event.currentTarget.value })} /></label>
            <label className="block text-sm font-medium">Description<input className={inputClass} maxLength={2000} value={current.description ?? ""} disabled={disabled} onChange={(event) => setDraft({ ...current, description: event.currentTarget.value })} /></label>
          </div>
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <NumberField label="Canvas width" value={current.width} min={1} max={compositionLimits.maxCanvas} disabled={disabled} onChange={(width) => setDraft({ ...current, width })} />
            <NumberField label="Canvas height" value={current.height} min={1} max={compositionLimits.maxCanvas} disabled={disabled} onChange={(height) => setDraft({ ...current, height })} />
            <div className="col-span-2 flex flex-wrap items-end gap-1.5">
              {([[1920, 1080], [3840, 2160], [1080, 1920]] as const).map(([width, height]) => <Button key={`${width}x${height}`} type="button" variant="secondary" size="sm" disabled={disabled} onClick={() => setDraft({ ...current, width, height })}>{width}×{height}</Button>)}
            </div>
          </div>
          <p className="text-xs text-muted-foreground">Positions are logical pixels on this canvas. Screens scale the whole canvas to fit, keeping its shape.</p>
        </CardContent></Card>
        <Card><CardHeader><CardTitle>Zones</CardTitle></CardHeader><CardContent className="space-y-3">
          <p className="text-xs text-muted-foreground">Higher stacking numbers draw on top. Empty zones are transparent. Temporary content replaces a zone's default until it expires or is cleared.</p>
          <ul className="space-y-3" aria-label="Composition zones">{current.layers.map((layer, index) => <LayerEditor
            key={`${index}:${savedIds.has(layer.id) ? layer.id : "new"}`}
            layer={layer}
            index={index}
            count={current.layers.length}
            savedIds={savedIds}
            canvas={current}
            disabled={disabled}
            selected={layer.id === selected}
            onSelect={() => setSelectedId(layer.id)}
            onChange={(patch) => update(index, patch)}
            onMove={(delta) => move(index, delta)}
            onRemove={() => setDraft({ ...current, layers: current.layers.filter((_, position) => position !== index) })}
            onDuplicate={() => duplicate(index)}
          />)}</ul>
          {canWrite && <Button type="button" variant="secondary" disabled={disabled || current.layers.length >= compositionLimits.maxLayers} onClick={add}>Add zone</Button>}
        </CardContent></Card>
      </div>
      <div className="space-y-5 xl:sticky xl:top-20">
        <Card><CardHeader><CardTitle>Preview</CardTitle></CardHeader><CardContent className="space-y-3">
          <CompositionPreview width={current.width} height={current.height} layers={current.layers} selectedId={selected} onSelect={setSelectedId} label={`${current.name || "Composition"} preview`} />
          <ul className="space-y-1 text-xs text-muted-foreground">{[...current.layers].sort((a, b) => b.zIndex - a.zIndex).map((layer) => <li key={layer.id} className="flex gap-2"><span className="font-mono text-foreground">{layer.id}</span><span className="tabular-nums">{layer.width}×{layer.height} at {layer.x},{layer.y} · z{layer.zIndex}</span><span className="min-w-0 truncate">{contentSummary(layer.content)}{layer.allowPlacements ? ` · open to ${layer.allowedKinds.map((kind) => contentKindLabels[kind].toLowerCase()).join(", ") || "nothing"}` : ""}</span></li>)}</ul>
        </CardContent></Card>
        {canWrite && <Card><CardContent className="space-y-3 pt-5">
          {problems.length > 0 && <ul role="status" aria-label="Problems to fix before saving" className="list-disc space-y-0.5 pl-5 text-xs text-status-warning">{problems.map((problem) => <li key={problem}>{problem}</li>)}</ul>}
          <div className="flex flex-wrap gap-2">
            <Button type="button" disabled={!dirty || problems.length > 0 || save.isPending} onClick={() => save.mutate(input)}>{save.isPending ? "Saving…" : "Save composition"}</Button>
            {dirty && <Button type="button" variant="ghost" disabled={save.isPending} onClick={() => setDraft(draftFrom(composition))}>Discard changes</Button>}
            <Button type="button" variant="ghost" className="ml-auto" disabled={remove.isPending} onClick={() => { if (window.confirm(`Delete composition “${composition.name}”? Screens and profiles must stop using it first.`)) remove.mutate(); }}>Delete</Button>
          </div>
          <p className="text-xs text-muted-foreground">Screens keep the version they were assigned. Saved changes reach a screen when it is assigned this composition again.</p>
          {mutationError instanceof Error && <p role="alert" className="text-sm text-destructive">{mutationMessage(mutationError, mutationError === remove.error)}</p>}
        </CardContent></Card>}
        {canAssign && <NodeAssignmentComposer fixedComposition={composition} title="Assign to a screen" />}
        {dirty && canAssign && <p className="text-xs text-muted-foreground">Assigning uses the last saved version. Save first to include your changes.</p>}
      </div>
    </div>
    <TechnicalDetails items={[{ label: "Composition ID", value: composition.id }, { label: "Revision", value: `v${composition.version}` }, { label: "Created", value: formatWhen(composition.createdAt) }, { label: "Updated", value: formatWhen(composition.updatedAt) }]} />
  </PageFrame>;
}
