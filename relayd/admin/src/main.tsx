import { render } from "preact";
import "./styles.css";
import { App } from "./app.tsx";
import { loadSession } from "./lib/store.ts";
import { loadTheme } from "./lib/theme.ts";

render(<App />, document.getElementById("app")!);
void loadSession();
void loadTheme().catch(() => {});
