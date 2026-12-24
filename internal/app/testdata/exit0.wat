;; Test module: exits with status 0.
;; Build: wat2wasm exit0.wat -o exit0.wasm
(module
  (import "wasi_snapshot_preview1" "proc_exit" (func $exit (param i32)))
  (memory (export "memory") 1)
  (func (export "_start") (call $exit (i32.const 0))))
