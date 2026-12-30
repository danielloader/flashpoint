import http from "node:http";
import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

// *.localhost is this machine. Browsers know that; Node asks the network.
const agent = new http.Agent({
  lookup: (_host, options, done) =>
    options.all ? done(null, [{ address: "127.0.0.1", family: 4 }]) : done(null, "127.0.0.1", 4),
});

export default defineConfig({
  plugins: [react()],
  server: {
    host: "127.0.0.1",
    port: Number(process.env.PORT ?? 5173),
    strictPort: true,
    proxy: {
      "/api": { target: `http://api.${process.env.WORKTREE}.localhost`, changeOrigin: true, agent },
    },
  },
});
