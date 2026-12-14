import { useQuery } from "@tanstack/react-query";
import { api, readApiResult } from "../api";
import type { Composition } from "../composition-model";

export const compositionKeys = {
  all: ["compositions"] as const,
  list: ["compositions", "list"] as const,
  detail: (compositionId: string) => ["compositions", "detail", compositionId] as const,
};

export async function listCompositions() {
  return readApiResult(await api.GET("/compositions", { params: { query: { limit: 100 } } }));
}

const fieldClass = "mt-1.5 h-10 w-full rounded-md border border-input bg-card px-3 text-sm font-normal";

/** Picks one saved composition by id: the composition counterpart of MediaTargetField for assignments and profiles. */
export function CompositionField({ label = "Composition", value, onChange, disabled = false, className }: { label?: string; value?: string; onChange: (composition: Composition | undefined) => void; disabled?: boolean; className?: string }) {
  const list = useQuery({ queryKey: compositionKeys.list, queryFn: listCompositions });
  const items = list.data?.items ?? [];
  const missing = Boolean(value) && list.isSuccess && !items.some((item) => item.id === value);
  return <label className={`block text-sm font-medium ${className ?? ""}`}>{label}
    <select className={fieldClass} value={value ?? ""} disabled={disabled || list.isPending} onChange={(event) => onChange(items.find((item) => item.id === event.currentTarget.value))}>
      <option value="">{list.isPending ? "Loading compositions…" : items.length ? "Choose a composition" : "No compositions yet"}</option>
      {missing && <option value={value}>Unavailable composition</option>}
      {items.map((item) => <option key={item.id} value={item.id}>{item.name} · {item.width}×{item.height} · {item.layers.length} {item.layers.length === 1 ? "zone" : "zones"}</option>)}
    </select>
    {list.isError && <span role="alert" className="mt-1 block text-xs font-normal text-destructive">Compositions could not be loaded: {list.error.message}</span>}
  </label>;
}
