import { defineConfig } from "vite";

// 这里不使用 Wails 的 typed-events / bindings 插件。
//
// GUI 与 daemon 之间走标准 HTTP（由 Go 层的 asset middleware 转发到 Unix socket），
// 不依赖 Go↔JS 绑定生成，因此前端可以脱离 Wails 单独在浏览器里调试，
// 这也是 DESIGN.md §4.2 选择 HTTP API 而非框架专有绑定的原因。
export default defineConfig({
  server: {
    host: "127.0.0.1",
    port: Number(process.env.WAILS_VITE_PORT) || 9245,
    strictPort: true,
  },
});
