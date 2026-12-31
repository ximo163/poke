package metrics

import "syscall"

func disks(mounts []string) []Disk {
	var out []Disk
	for _, m := range mounts {
		var st syscall.Statfs_t
		if syscall.Statfs(m, &st) != nil || st.Blocks == 0 {
			continue
		}
		d := Disk{Mount: m}
		// 和 df 的算法一致：分母不含留给 root 的部分
		used := st.Blocks - st.Bfree
		d.UsedPct = 100 * float64(used) / float64(used+st.Bavail)
		if st.Files > 0 { // btrfs 没有 inode 总数
			d.InodePct = 100 * float64(st.Files-st.Ffree) / float64(st.Files)
		}
		out = append(out, d)
	}
	return out
}
