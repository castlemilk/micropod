import type { Config } from "tailwindcss";

const config: Config = {
  content: ["./src/**/*.{ts,tsx}"],
  theme: {
    // Corners are square, as on the rest of the site; switches stay round.
    borderRadius: { none: "0", sm: "0", DEFAULT: "0", md: "0", lg: "0", xl: "0", full: "9999px" },
    extend: {
      colors: {
        background: "var(--bg)",
        card: "var(--bg-card)",
        secondary: "var(--bg-secondary)",
        foreground: "var(--fg)",
        muted: "var(--fg-muted)",
        border: "var(--border)",
        primary: "var(--primary)",
        success: "var(--success)",
        warn: "var(--warn)",
        destructive: "var(--destructive)",
      },
      fontFamily: {
        sans: ["'Mona Sans'", "system-ui", "sans-serif"],
        mono: ["'JetBrains Mono'", "ui-monospace", "monospace"],
      },
    },
  },
  plugins: [],
};

export default config;
