import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import type { LucideIcon } from "lucide-preact";

export interface Command {
  label: string;
  kind: string;
  icon: LucideIcon;
  run: () => void;
}

/** Every word has to match. A match at the start of the label ranks first. */
function search(commands: Command[], query: string): Command[] {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return commands;
  return commands
    .map((command) => ({ command, label: command.label.toLowerCase(), all: `${command.label} ${command.kind}`.toLowerCase() }))
    .filter(({ all }) => words.every((word) => all.includes(word)))
    .sort((a, b) => Number(b.label.startsWith(words[0])) - Number(a.label.startsWith(words[0])))
    .map(({ command }) => command);
}

export function Palette({ commands, onClose }: { commands: Command[]; onClose: () => void }) {
  const ref = useRef<HTMLDialogElement>(null);
  const [query, setQuery] = useState("");
  const [at, setAt] = useState(0);
  const list = useMemo(() => search(commands, query).slice(0, 60), [query]);
  useEffect(() => {
    const dialog = ref.current!;
    dialog.showModal();
    return () => dialog.close();
  }, []);
  useEffect(() => {
    ref.current?.querySelector('[aria-selected="true"]')?.scrollIntoView({ block: "nearest" });
  }, [at, list]);
  const run = (command: Command | undefined) => {
    if (!command) return;
    onClose();
    command.run();
  };
  return (
    <dialog ref={ref} class="palette" aria-label="Search and run commands" onClose={onClose} onPointerDown={(e) => e.target === e.currentTarget && onClose()}>
      <input
        autofocus
        role="combobox"
        aria-expanded="true"
        aria-controls="palette-list"
        aria-activedescendant={list[at] ? `palette-${at}` : undefined}
        aria-label="Search"
        placeholder="Search projects, lanes, pages and actions"
        value={query}
        onInput={(e) => {
          setQuery(e.currentTarget.value);
          setAt(0);
        }}
        onKeyDown={(e) => {
          if (e.key === "Enter") run(list[at]);
          else if (e.key === "ArrowDown") setAt((n) => (n + 1) % Math.max(1, list.length));
          else if (e.key === "ArrowUp") setAt((n) => (n - 1 + list.length) % Math.max(1, list.length));
          else return;
          e.preventDefault();
        }}
      />
      {list.length ? (
        <ul id="palette-list" role="listbox">
          {list.map((command, i) => (
            <li key={`${command.kind}/${command.label}`} id={`palette-${i}`} role="option" aria-selected={i === at} onPointerMove={() => setAt(i)} onClick={() => run(command)}>
              <command.icon size={16} />
              {command.label}
              <small>{command.kind}</small>
            </li>
          ))}
        </ul>
      ) : (
        <p>Nothing matches “{query}”.</p>
      )}
    </dialog>
  );
}
