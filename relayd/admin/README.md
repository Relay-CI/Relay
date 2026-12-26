# Relay Admin

The dashboard that `relayd` serves at `/dashboard/`. Preact, TypeScript and Vite. The build goes to `../ui`, which is embedded in the Go binary.

```sh
npm ci
RELAYD=http://127.0.0.1:8080 npm run dev   # development server, API calls go to a running relayd
npm test                                   # unit tests, need Node 22.18 or newer
npm run build                              # type check, bundle, compress; run before `go build`
```

## Layout

| Path | Contents |
| --- | --- |
| `src/pages/` | One file per page. Each is loaded on demand and can export `preload(lane)` or `warm()` to fetch its data when a link is hovered. |
| `src/shell/` | Sidebar, lane tabs, command palette, dialogs for new lanes and deployments. |
| `src/ui/` | Shared controls, charts and the log view. |
| `src/lib/` | API client, router, live state, query cache, formatting. |
| `src/styles.css` | All styles. Colours are `--relay-*` variables, which themes and custom CSS override. |

- The address holds the page and the lane: `/dashboard/p/<project>/<page>?lane=<env>/<branch>`. The last project and lane are remembered in the browser.
- Projects, lanes and deployments arrive over `/api/events`. Everything else is cached by `useQuery`, shown at once and refreshed in the background.
- Preact 11 does not add `px` to numbers in `style`. Write `"6px"`.
- Headings and controls use Relay Form, the typeface of relayd.run. The licences of the other fonts are in `src/fonts/licenses`.

The previous dashboard is kept in `../archive/ui-src-next` for reference. Nothing builds or serves it.
