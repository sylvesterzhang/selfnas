package main

import (
    "os"
    "path/filepath"
    "testing"
    "time"
)

func TestCleanStalePartsFix(t *testing.T) {
    dir := t.TempDir()
    oldPart := filepath.Join(dir, "aa", "old.mp4.x.part")
    newPart := filepath.Join(dir, "bb", "new.mp4.y.part")
    good := filepath.Join(dir, "cc", "good.mp4")
    os.MkdirAll(filepath.Dir(oldPart), 0755)
    os.MkdirAll(filepath.Dir(newPart), 0755)
    os.MkdirAll(filepath.Dir(good), 0755)
    for _, p := range []string{oldPart, newPart, good} { os.WriteFile(p, []byte("x"), 0644) }
    old := time.Now().Add(-3 * time.Hour)
    os.Chtimes(oldPart, old, old)

    cleanStaleParts(dir)

    if _, err := os.Stat(oldPart); !os.IsNotExist(err) { t.Errorf("陈旧 .part 应被删除，实际 err=%v", err) }
    if _, err := os.Stat(newPart); err != nil { t.Errorf("新 .part 应保留，实际 err=%v", err) }
    if _, err := os.Stat(good); err != nil { t.Errorf("正常 mp4 应保留，实际 err=%v", err) }
    t.Log("陈旧 part 已删、新 part 与正常 mp4 保留")
}
