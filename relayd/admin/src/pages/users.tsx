import { useState } from "preact/hooks";
import { Plus, Trash2, UserPlus } from "lucide-preact";
import { createUser, deleteUser, getUsers, updateUser, type User, type UserPermission } from "../lib/api.ts";
import { ago } from "../lib/format.ts";
import { prefetch, useQuery } from "../lib/query.ts";
import { useStore } from "../lib/store.ts";
import { Button, Dialog, Field, IconButton, Input, LoadError, Page, Select, Skeleton, confirm, useAction, type Option } from "../ui/kit.tsx";
import { OwnerOnly } from "../ui/owner-page.tsx";

const ROLES: (Option & { hint: string })[] = [
  { value: "owner", label: "Owner", hint: "Everything, including people and server settings." },
  { value: "admin", label: "Admin", hint: "Deploys and changes every project." },
  { value: "deployer", label: "Deployer", hint: "Deploys and changes every project." },
  { value: "viewer", label: "Viewer", hint: "Reads every project, changes nothing." },
];
const LANE_ROLES = ROLES.filter((r) => r.value !== "owner");
const ENVS: Option[] = [
  { value: "*", label: "All environments" },
  { value: "prod", label: "Production" },
  { value: "staging", label: "Staging" },
  { value: "dev", label: "Development" },
  { value: "preview", label: "Preview" },
];
const label = (role: string) => ROLES.find((r) => r.value === role)?.label ?? role;

export const warm = () => prefetch("users", getUsers);

export default function UsersPage() {
  return (
    <OwnerOnly title="Users">
      <UserList />
    </OwnerOnly>
  );
}

function UserList() {
  const query = useQuery("users", getUsers);
  const { session } = useStore();
  const [editing, setEditing] = useState<User | "new" | null>(null);
  const { busy, run } = useAction();
  const remove = async (user: User) => {
    if (!(await confirm({ title: `Delete ${user.username}?`, body: "This person can no longer sign in. Their deployments stay.", action: "Delete user" }))) return;
    if (await run(user.id, () => deleteUser(user.id), `${user.username} deleted`)) void query.refresh().catch(() => {});
  };
  return (
    <Page
      title="Users"
      intro="People who can sign in to this server, and what each may do."
      actions={
        <Button tone="primary" icon={<UserPlus size={15} />} onClick={() => setEditing("new")}>
          Add user
        </Button>
      }
    >
      {query.error && <LoadError what="users" error={query.error} retry={query.refresh} />}
      {query.loading && <Skeleton />}
      {query.data && (
        <div class="table-box">
          <table class="table stack-table">
            <thead>
              <tr>
                <th>User</th>
                <th>Role</th>
                <th>Extra access</th>
                <th>Added</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {query.data.map((user) => {
                const self = user.username === session?.user?.username;
                return (
                  <tr key={user.id}>
                    <td>
                      <span class="name">{user.username}</span>
                      {self && <small>You</small>}
                    </td>
                    <td>{label(user.role)}</td>
                    <td class="quiet">
                      {user.permissions?.length
                        ? user.permissions.map((p) => (
                            <div key={`${p.app}/${p.env}`}>
                              {label(p.role)} in {p.app === "*" ? "all projects" : p.app}
                              {p.env === "*" ? "" : `, ${p.env}`}
                            </div>
                          ))
                        : "–"}
                    </td>
                    <td class="quiet" data-label="Added">
                      {ago(user.created_at)}
                    </td>
                    <td class="end">
                      <span class="row" style={{ flexWrap: "nowrap", justifyContent: "flex-end", gap: "6px" }}>
                        <Button small onClick={() => setEditing(user)}>
                          Edit access
                        </Button>
                        <IconButton label={self ? "You cannot delete your own account" : `Delete ${user.username}`} disabled={self || busy === user.id} onClick={() => void remove(user)}>
                          <Trash2 size={15} />
                        </IconButton>
                      </span>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {editing && (
        <Editor
          user={editing === "new" ? null : editing}
          onClose={() => setEditing(null)}
          onSaved={() => {
            setEditing(null);
            void query.refresh().catch(() => {});
          }}
        />
      )}
    </Page>
  );
}

function Editor({ user, onClose, onSaved }: { user: User | null; onClose: () => void; onSaved: () => void }) {
  const { projects } = useStore();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [role, setRole] = useState(user?.role ?? "deployer");
  const [rules, setRules] = useState<UserPermission[]>(user?.permissions ?? []);
  const { busy, run } = useAction();
  const change = (i: number, patch: Partial<UserPermission>) => setRules(rules.map((r, at) => (at === i ? { ...r, ...patch } : r)));
  // A rule can name a project that is gone, or not there yet.
  const apps = [...new Set(["*", ...projects.map((p) => p.name), ...rules.map((r) => r.app)])].map((app) => ({ value: app, label: app === "*" ? "All projects" : app }));
  const valid = user || (username.trim() && password.length >= 8);
  async function submit() {
    if (!valid) return;
    const permissions = [...new Map(rules.map((r) => [`${r.app}/${r.env}`, r])).values()];
    const save = () => (user ? updateUser(user.id, { role, permissions }) : createUser({ username: username.trim(), password, role, permissions }));
    if (await run("save", save, user ? `Access of ${user.username} saved` : `${username.trim()} can sign in now`)) onSaved();
  }
  return (
    <Dialog
      wide
      title={user ? `Access of ${user.username}` : "Add user"}
      onClose={onClose}
      onSubmit={submit}
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" tone="primary" busy={busy !== ""} disabled={!valid}>
            {user ? "Save access" : "Add user"}
          </Button>
        </>
      }
    >
      {!user && (
        <div class="form">
          <Field label="Username">
            <Input value={username} onInput={setUsername} required autofocus />
          </Field>
          <Field label="Password" hint="At least 8 characters.">
            <Input type="password" autocomplete="new-password" value={password} onInput={setPassword} minLength={8} required />
          </Field>
        </div>
      )}
      <Field label="Role" hint={ROLES.find((r) => r.value === role)?.hint}>
        <Select value={role} options={ROLES} onChange={setRole} />
      </Field>
      <div class="field">
        <span class="field-label">Different access for some projects</span>
        <span class="field-hint">A rule replaces the role for that project and environment.</span>
        <ul class="list">
          {rules.map((rule, i) => (
            <li key={i}>
              <div class="form grow" style={{ gridTemplateColumns: "repeat(auto-fit, minmax(130px, 1fr))", gap: "8px" }}>
                <Select aria-label="Project" value={rule.app} options={apps} onChange={(app) => change(i, { app })} />
                <Select aria-label="Environment" value={rule.env} options={ENVS} onChange={(env) => change(i, { env })} />
                <Select aria-label="Role" value={rule.role} options={LANE_ROLES} onChange={(value) => change(i, { role: value })} />
              </div>
              <IconButton label="Remove rule" onClick={() => setRules(rules.filter((_, at) => at !== i))}>
                <Trash2 size={15} />
              </IconButton>
            </li>
          ))}
        </ul>
        <div>
          <Button small icon={<Plus size={14} />} onClick={() => setRules([...rules, { app: projects[0]?.name ?? "*", env: "*", role: "viewer" }])}>
            Add rule
          </Button>
        </div>
      </div>
    </Dialog>
  );
}
