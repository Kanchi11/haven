import { describe, expect, it } from "vitest";
import { act, render, screen } from "@testing-library/react";
import { useAsync } from "./hooks";

function Probe({ id, load }: { id: string; load: (id: string) => Promise<string> }) {
  const r = useAsync("k/" + id, () => load(id));
  return <p>{r.loading ? "loading" : r.data}</p>;
}

describe("useAsync", () => {
  it("never lets a slow earlier answer overwrite a newer one", async () => {
    const pending: Record<string, (v: string) => void> = {};
    const load = (id: string) => new Promise<string>((res) => (pending[id] = res));
    const { rerender } = render(<Probe id="a" load={load} />);
    rerender(<Probe id="b" load={load} />);
    await act(async () => pending.b!("answer for b"));
    await act(async () => pending.a!("answer for a")); // arrives late
    expect(screen.getByText("answer for b")).toBeInTheDocument();
  });
});
