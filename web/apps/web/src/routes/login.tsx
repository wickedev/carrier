import * as React from "react";
import { Github } from "lucide-react";
import { Button, buttonVariants } from "@carrier/ui";
import { Input } from "../components/primitives";
import { api } from "../api/client";

/** Human-readable messages for the server's auth error codes. */
const ERROR_LABELS: Record<string, string> = {
  invalid_credentials: "Incorrect email or password.",
  invalid_body: "Please enter a valid email and password.",
  "dev login disabled": "Password sign-in is disabled on this server. Use GitHub.",
};

// In dev only (never in a production build — import.meta.env.DEV is false there),
// prefill the form with the seeded dev credentials so you can sign in with one
// click. Overridable via VITE_DEV_EMAIL / VITE_DEV_PASSWORD.
const devEnv = import.meta.env as unknown as {
  VITE_DEV_EMAIL?: string;
  VITE_DEV_PASSWORD?: string;
};
const DEV_EMAIL = import.meta.env.DEV
  ? (devEnv.VITE_DEV_EMAIL ?? "dev@carrier.local")
  : "";
const DEV_PASSWORD = import.meta.env.DEV
  ? (devEnv.VITE_DEV_PASSWORD ?? "carrierdev")
  : "";

/** /login — email/password dev sign-in (seeded via DEV_USER_EMAIL/PASSWORD on
 *  the server) plus GitHub SSO. The BFF-era self-serve register flow was
 *  retired with the unified server (plan 02 Phase U2: dev-login + OAuth). */
export function LoginPage() {
  const [email, setEmail] = React.useState(DEV_EMAIL);
  const [password, setPassword] = React.useState(DEV_PASSWORD);
  const [error, setError] = React.useState<string | null>(null);
  const [busy, setBusy] = React.useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await api.login({ email, password });
      // Reload so the root loader re-fetches /me with the new session cookie.
      window.location.assign("/");
    } catch (err) {
      const code = err instanceof Error ? err.message : "error";
      setError(ERROR_LABELS[code] ?? "Something went wrong. Please try again.");
      setBusy(false);
    }
  };

  return (
    <div className="relative flex h-full flex-col items-center justify-center gap-6 bg-bg text-fg">
      <div className="flex flex-col items-center gap-2">
        <h1 className="font-display text-2xl font-bold uppercase tracking-[0.15em]">Carrier</h1>
        <p className="text-xs uppercase tracking-[0.1em] text-fg-muted">
          Sign in to access your projects.
        </p>
      </div>

      <form
        onSubmit={submit}
        className="flex w-72 flex-col gap-3"
        data-testid="password-auth-form"
      >
        <Input
          type="email"
          required
          value={email}
          onChange={(e) => setEmail(e.target.value)}
          placeholder="you@example.com"
          aria-label="Email"
          autoComplete="email"
        />
        <Input
          type="password"
          required
          value={password}
          onChange={(e) => setPassword(e.target.value)}
          placeholder="Password"
          aria-label="Password"
          autoComplete="current-password"
        />
        {error ? (
          <p className="text-sm text-danger" role="alert">
            {error}
          </p>
        ) : null}
        <Button
          type="submit"
          disabled={busy || !email || !password}
          className="btn-primary"
        >
          Sign in
        </Button>
      </form>

      <a href="/api/auth/github" className={buttonVariants({ variant: "outline" })}>
        <Github className="h-4 w-4" aria-hidden />
        Sign in with GitHub
      </a>
    </div>
  );
}
