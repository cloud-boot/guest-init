;; Test module: never returns.
;; Build: wat2wasm spin.wat -o spin.wasm
(module
  (memory (export "memory") 1)
  (func (export "_start") (loop $l (br $l))))
