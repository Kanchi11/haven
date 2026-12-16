import { useState, type FormEvent } from "react";
import { api } from "../../api";
import { useAsync } from "../../hooks";
import { Empty, ErrorNote, Loading, NeedsRole, isForbidden, when } from "../../components/ui";

export function Secrets({ app }: { app: string }) {
  const secrets = useAsync("secrets/" + app, () => api.secrets(app));
  const [name, setName] = useState("");
  const [value, setValue] = useState("");
  const [error, setError] = useState<Error>();
  const [busy, setBusy] = useState(false);

  async function save(set: Record<string, string>, unset: string[]) {
    setBusy(true);
    setError(undefined);
    try {
      await api.setSecrets(app, set, unset);
      secrets.reload();
      return true;
    } catch (e) {
      setError(e as Error);
      return false;
    } finally {
      setBusy(false);
    }
  }

  async function onAdd(e: FormEvent) {
    e.preventDefault();
    if (await save({ [name.trim()]: value }, [])) {
      setName("");
      setValue(""); // never keep a secret in the page longer than needed
    }
  }

  if (isForbidden(secrets.error)) return <NeedsRole what="its secrets" />;
  return (
    <div className="stack">
      <p className="muted">
        Secrets reach the app as environment variables and are encrypted at rest. Values are write-only: nobody can
        read them back here, and they are hidden in logs. Saving restarts the app.
      </p>
      <ErrorNote error={secrets.error ?? error} />
      {secrets.loading && !secrets.data && <Loading />}
      {secrets.data && secrets.data.length === 0 && <Empty>No secrets yet.</Empty>}
      {secrets.data && secrets.data.length > 0 && (
        <table>
          <thead>
            <tr>
              <th scope="col">Name</th>
              <th scope="col">Updated</th>
              <th scope="col">By</th>
              <th scope="col">
                <span className="visually-hidden">Remove</span>
              </th>
            </tr>
          </thead>
          <tbody>
            {secrets.data.map((s) => (
              <tr key={s.name}>
                <td>
                  <code>{s.name}</code>
                </td>
                <td>{when(s.updated)}</td>
                <td>{s.by}</td>
                <td>
                  <button type="button" className="link" disabled={busy} onClick={() => save({}, [s.name])}>
                    Remove
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <form className="card" onSubmit={onAdd}>
        <h2>Add or replace a secret</h2>
        <label>
          Name
          <input
            value={name}
            onChange={(e) => setName(e.target.value.toUpperCase())}
            placeholder="API_KEY"
            pattern="[A-Z_][A-Z0-9_]*"
            required
            autoComplete="off"
            spellCheck={false}
          />
        </label>
        <label>
          Value
          <input type="password" value={value} onChange={(e) => setValue(e.target.value)} required autoComplete="new-password" />
        </label>
        <button type="submit" disabled={busy || !name || !value}>
          Save
        </button>
      </form>
    </div>
  );
}
