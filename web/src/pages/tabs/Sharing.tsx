import { useState, type FormEvent } from "react";
import { api, describeSubject, subjectFromInput, type Grant, type Role } from "../../api";
import { useAsync } from "../../hooks";
import { ErrorNote, Loading, NeedsRole, isForbidden } from "../../components/ui";

const roleHelp: Record<Role, string> = {
  viewer: "can open the app",
  editor: "can also deploy, see logs and set secrets",
  owner: "can also share and delete",
};

export function Sharing({ app }: { app: string }) {
  const grants = useAsync("access/" + app, () => api.access(app));
  const [who, setWho] = useState("");
  const [role, setRole] = useState<Role>("viewer");
  const [error, setError] = useState<Error>();
  const [busy, setBusy] = useState(false);

  async function change(add: Grant[], remove: Grant[]) {
    setBusy(true);
    setError(undefined);
    try {
      await api.changeAccess(app, add, remove);
      grants.reload();
      return true;
    } catch (e) {
      setError(e as Error);
      return false;
    } finally {
      setBusy(false);
    }
  }

  async function onShare(e: FormEvent) {
    e.preventDefault();
    if (await change([{ relation: role, subject: subjectFromInput(who) }], [])) setWho("");
  }

  if (isForbidden(grants.error)) return <NeedsRole what="who has access" />;
  const owners = (grants.data ?? []).filter((g) => g.relation === "owner").length;
  return (
    <div className="stack">
      <ErrorNote error={grants.error ?? error} />
      {grants.loading && !grants.data && <Loading />}
      {grants.data && (
        <table>
          <thead>
            <tr>
              <th scope="col">Who</th>
              <th scope="col">Role</th>
              <th scope="col">
                <span className="visually-hidden">Remove</span>
              </th>
            </tr>
          </thead>
          <tbody>
            {grants.data.map((g) => (
              <tr key={g.relation + g.subject}>
                <td>{describeSubject(g.subject)}</td>
                <td>{g.relation}</td>
                <td>
                  <button
                    type="button"
                    className="link"
                    disabled={busy || (g.relation === "owner" && owners === 1)}
                    title={g.relation === "owner" && owners === 1 ? "An app needs at least one owner" : undefined}
                    onClick={() => change([], [{ relation: g.relation, subject: g.subject }])}
                  >
                    Remove
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <form className="card" onSubmit={onShare}>
        <h2>Share</h2>
        <label>
          Email, <code>@company.com</code> for a whole domain, or <code>anyone</code> for everyone signed in
          <input value={who} onChange={(e) => setWho(e.target.value)} placeholder="sam@company.com" required />
        </label>
        <fieldset>
          <legend>Role</legend>
          {(Object.keys(roleHelp) as Role[]).map((r) => (
            <label key={r} className="radio">
              <input type="radio" name="role" value={r} checked={role === r} onChange={() => setRole(r)} />
              <b>{r}</b> <span className="muted">{roleHelp[r]}</span>
            </label>
          ))}
        </fieldset>
        <button type="submit" disabled={busy || !who.trim()}>
          Share
        </button>
      </form>
    </div>
  );
}
