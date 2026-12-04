import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

function devApiTarget(value: string | undefined): string | undefined {
  if (!value) return undefined
  const match = /^http:\/\/127\.0\.0\.1:([1-9][0-9]{0,4})\/?$/.exec(value)
  const port = match ? Number(match[1]) : 0
  if (port === 0 || port === 9091 || port > 65535) {
    throw new Error('EP_DEV_API_URL must be http://127.0.0.1:<isolated port> (not 9091)')
  }
  return `http://127.0.0.1:${port}`
}

export default defineConfig(({ command, isPreview }) => {
  const target = command === 'serve' && !isPreview ? devApiTarget(process.env.EP_DEV_API_URL) : undefined
  return {
    plugins: [react()],
    server: {
      port: 5176,
      proxy: target ? { '/api': { target, changeOrigin: true } } : undefined,
    },
    build: {
      outDir: '../internal/monitor/assets/dist',
      emptyOutDir: true,
      sourcemap: false,
      rollupOptions: {
        output: {
          manualChunks: {
            echarts: ['echarts'],
            vendor: ['react', 'react-dom', '@tanstack/react-query', 'zustand'],
          },
        },
      },
    },
  }
})
