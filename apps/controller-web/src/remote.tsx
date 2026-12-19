import { createRoot } from "react-dom/client";
import "@cuelight/controller-ui/styles.css";
import { RemoteControlPage } from "./phone-remote";

const sessionId = /^\/remote\/([\w-]+)$/.exec(window.location.pathname)?.[1];
if (sessionId) createRoot(document.getElementById("root")!).render(<RemoteControlPage sessionId={sessionId} />);
