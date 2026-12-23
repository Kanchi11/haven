import { Command } from "../components/ui";

const host = typeof window === "undefined" ? "" : window.location.host.replace(/^console\./, "");

export function StartPage() {
  return (
    <section className="start">
      <h1>Get started</h1>
      <p className="lede">Haven runs a folder of code, or a container image, as a web app with its own address, sign-in, logs and metrics.</p>
      <ol className="steps">
        <li>
          <h2>Install the command line tool</h2>
          <p>
            Download <code>haven</code> for your machine from the project's releases, or build it with Go:
          </p>
          <Command>go install github.com/Kanchi11/haven/cmd/haven@latest</Command>
        </li>
        <li>
          <h2>Point it at this Haven and sign in</h2>
          <Command>{`export HAVEN_DOMAIN=${host || "<your domain>"}`}</Command>
          <Command>haven login</Command>
          <p className="muted">A browser window opens; sign in there and come back.</p>
        </li>
        <li>
          <h2>Deploy</h2>
          <p>From a folder with an <code>index.html</code>, a <code>package.json</code> or a <code>requirements.txt</code>:</p>
          <Command>haven deploy . --name my-app</Command>
          <p>Or from a container image:</p>
          <Command>haven deploy --image nginx:alpine --name web</Command>
        </li>
        <li>
          <h2>Share it</h2>
          <p>Apps are private until shared. Give a colleague access, or everyone at your company:</p>
          <Command>haven share my-app sam@company.com</Command>
        </li>
      </ol>
    </section>
  );
}
