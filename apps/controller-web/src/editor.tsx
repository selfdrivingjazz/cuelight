import { ControllerThemeProvider } from "./theme";
import { useState } from "react";
import { createRoot } from "react-dom/client";
import { Button, ToastProvider } from "@cuelight/controller-ui";
import "@cuelight/controller-ui/styles.css";
import { QueryClient, QueryClientProvider, useMutation } from "@tanstack/react-query";
import { createRootRoute, createRoute, createRouter, Outlet, RouterProvider, useParams } from "@tanstack/react-router";
import { AuthProvider, consumeEditorLink, useAuth } from "./auth";
import { api, mutationKey, readApiResult } from "./api";
import { PlaylistAuthoringDetailPage, PlaylistAuthoringListPage, type AuthoringQuerySeam } from "./authoring-details";
import { MediaDetailPage, MediaLibraryPage, normalizeMediaSearch, type Media } from "./media-library";
import { MediaPicker } from "./components/MediaPicker";

// Do this before constructing router history or making any requests.
consumeEditorLink();
const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 30_000 } } });
const visuals: AuthoringQuerySeam = {
  async query({ assetIds }) {
    if (!assetIds.length) return {};
    return { media: readApiResult(await api.GET("/media", { params: { query: { assetId: [...assetIds], limit: 100, playable: true } } })) };
  },
};

function Library() {
  const auth = useAuth();
  if (auth.state === "checking") return <main className="p-6">Opening library…</main>;
  if (!auth.operator?.scopes.includes("library_edit")) return <main className="mx-auto max-w-md space-y-3 p-6">
    <h1 className="text-xl font-semibold">Sign in to Cuelight</h1>
    <p>Open a new editor link on the local network.</p>
  </main>;
  return <div className="mx-auto max-w-6xl">
    <nav aria-label="Library" className="flex items-center gap-5 border-b border-border px-4 py-3 text-sm font-medium">
      <a href="/control/library/playlists">Playlists</a>
      <a href="/control/library/media">Media</a>
      <Button className="ml-auto" variant="ghost" onClick={() => void auth.signOut()}>Sign out</Button>
    </nav>
    <main className="min-w-0 px-4 py-6"><Outlet /></main>
  </div>;
}

function Playlists() {
  const [name, setName] = useState("");
  const [open, setOpen] = useState(false);
  const create = useMutation({
    mutationFn: async (selection: Media[]) => readApiResult(await api.POST("/playlists", {
      params: { header: { "Idempotency-Key": mutationKey() } },
      body: { name: name.trim(), items: selection.map((item, index) => ({ mediaId: item.id, title: item.title, position: index + 1, durationSeconds: Math.max(1, Math.round(item.durationSeconds || 60)) })) },
    })),
    onSuccess: (playlist) => location.assign(`/control/library/playlists/${playlist.id}`),
  });
  return <div className="space-y-6">
    <form className="flex flex-wrap items-end gap-3" onSubmit={(e) => { e.preventDefault(); setOpen(true); }}>
      <label className="grid gap-1 text-sm font-medium">New playlist<input className="h-10 rounded-md border border-input bg-background px-3" required value={name} onChange={(e) => setName(e.currentTarget.value)} /></label>
      <Button disabled={!name.trim() || create.isPending} type="submit">Choose media</Button>
      {create.error && <p role="alert">{create.error.message}</p>}
    </form>
    {open && <MediaPicker open onOpenChange={setOpen} kinds={["image", "video", "web"]} filter={(item) => !item.appAccess} confirmLabel={() => "Create playlist"} onConfirm={(items) => create.mutate(items)} />}
    <PlaylistAuthoringListPage />
  </div>;
}

function Playlist() {
  const { playlistId = "" } = useParams({ strict: false });
  return <PlaylistAuthoringDetailPage playlistId={playlistId} querySeam={visuals} />;
}
const root = createRootRoute({ component: Library });
const routeTree = root.addChildren([
  createRoute({ getParentRoute: () => root, path: "/library/playlists", component: Playlists }),
  createRoute({ getParentRoute: () => root, path: "/library/playlists/$playlistId", component: Playlist }),
  createRoute({ getParentRoute: () => root, path: "/library/media", validateSearch: normalizeMediaSearch, component: MediaLibraryPage }),
  createRoute({ getParentRoute: () => root, path: "/library/media/$mediaId", component: MediaDetailPage }),
]);
const router = createRouter({ routeTree, basepath: "/control" });
createRoot(document.getElementById("root")!).render(
  <ControllerThemeProvider><QueryClientProvider client={queryClient}><AuthProvider>
    <ToastProvider><RouterProvider router={router} /></ToastProvider>
  </AuthProvider></QueryClientProvider></ControllerThemeProvider>,
);
