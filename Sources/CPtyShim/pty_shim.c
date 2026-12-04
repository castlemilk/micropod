#include "pty_shim.h"

#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/proc.h>
#include <sys/proc_info.h>
#include <sys/wait.h>
#include <unistd.h>
#include <util.h>
#include <sys/sysctl.h>
#include <libproc.h>

int micropod_process_birth(pid_t pid, uid_t *uid, int64_t *seconds, int64_t *microseconds) {
    int query[] = { CTL_KERN, KERN_PROC, KERN_PROC_PID, pid };
    struct kinfo_proc info;
    size_t size = sizeof(info);
    if (pid <= 0 || sysctl(query, 4, &info, &size, NULL, 0) != 0) return -1;
    if (size == 0) return 1;
    if (size != sizeof(info) || info.kp_proc.p_pid != pid) return -1;
    *uid = info.kp_eproc.e_ucred.cr_uid;
    *seconds = info.kp_proc.p_starttime.tv_sec;
    *microseconds = info.kp_proc.p_starttime.tv_usec;
    return 0;
}

/* PROC_PIDTBSDINFO is restricted to the caller's uid. KERN_PROC_PID supplies
 * this identity for launchd's root and dedicated-account children as well. */
int micropod_process_parent(pid_t pid, pid_t *parent) {
    int query[] = { CTL_KERN, KERN_PROC, KERN_PROC_PID, pid };
    struct kinfo_proc info;
    size_t size = sizeof(info);
    if (pid <= 0 || sysctl(query, 4, &info, &size, NULL, 0) != 0) return -1;
    if (size == 0) return 1;
    if (size != sizeof(info) || info.kp_proc.p_pid != pid) return -1;
    *parent = info.kp_eproc.e_ppid;
    return 0;
}

/* Refuse a full/truncated process inventory rather than treating it as idle. */
int micropod_uid_processes(uid_t uid, pid_t *pids, int capacity) {
    if (capacity <= 0 || capacity > 16384) { errno = EINVAL; return -1; }
    int size = capacity * (int)sizeof(pid_t);
    errno = 0;
    int bytes = proc_listpids(PROC_UID_ONLY, uid, pids, size);
    if (bytes < 0 || (bytes == 0 && errno != 0)) return -1;
    if (bytes >= size || bytes % sizeof(pid_t) != 0) { errno = EOVERFLOW; return -1; }
    return bytes / (int)sizeof(pid_t);
}
/* 1 = a kernel-observed zombie (cannot issue an action), -1 = unknown. */
int micropod_process_path(pid_t pid, char *path, int capacity) {
    int query[] = { CTL_KERN, KERN_PROC, KERN_PROC_PID, pid };
    struct kinfo_proc info;
    size_t size = sizeof(info);
    if (sysctl(query, 4, &info, &size, NULL, 0) != 0 || size != sizeof(info)) return -1;
    if (info.kp_proc.p_stat == SZOMB) return 1;
    if (proc_pidpath(pid, path, capacity) <= 0) return -1;
    return 0;
}

/* proc_pidpath cannot name an executable that was deleted or replaced on
 * disk while it runs (ENOENT), but the kernel still knows the file: every
 * vnode-backed mapping reports its device and inode, the executable's own
 * __TEXT among them. Adjacent mappings of one file are written once; the
 * caller removes the remaining duplicates. Returns how many were written, or
 * -1 with errno: ESRCH the process is gone, EOVERFLOW more than `capacity`,
 * ENOENT no address space could be read (an exiting process), other: unknown.
 * A mapping whose vnode is being reclaimed (forced unmount) reports no
 * vnode; such a file is on no mounted volume. */
int micropod_process_mapped_files(pid_t pid, uint32_t *devices, uint64_t *inodes, int capacity) {
    if (pid <= 0 || capacity <= 0) { errno = EINVAL; return -1; }
    int count = 0;
    int regions = 0;
    uint64_t address = 0;
    for (;;) {
        struct proc_regionwithpathinfo info;
        errno = 0;
        int bytes = proc_pidinfo(pid, PROC_PIDREGIONPATHINFO, address, &info, (int)sizeof(info));
        if (bytes <= 0) {
            /* EINVAL: no region at or above `address`, the end of the map;
             * before any region it means the task has no map to read. */
            if (errno == EINVAL && regions > 0) return count;
            if (errno == EINVAL || errno == 0) errno = ENOENT;
            return -1;
        }
        if (bytes != (int)sizeof(info)) { errno = EIO; return -1; }
        regions += 1;
        struct vinfo_stat *file = &info.prp_vip.vip_vi.vi_stat;
        if (file->vst_dev != 0 || file->vst_ino != 0) {
            if (count == 0 || devices[count - 1] != file->vst_dev || inodes[count - 1] != file->vst_ino) {
                if (count == capacity) { errno = EOVERFLOW; return -1; }
                devices[count] = file->vst_dev;
                inodes[count] = file->vst_ino;
                count += 1;
            }
        }
        uint64_t next = info.prp_prinfo.pri_address + info.prp_prinfo.pri_size;
        if (next <= address) { errno = EIO; return -1; }
        address = next;
    }
}

/* 1 = a zombie, or a process that has begun exiting (P_WEXIT): it never
 * executes another file. 0 = live. -1 = gone or unknown. */
int micropod_process_exiting(pid_t pid) {
    int query[] = { CTL_KERN, KERN_PROC, KERN_PROC_PID, pid };
    struct kinfo_proc info;
    size_t size = sizeof(info);
    if (pid <= 0 || sysctl(query, 4, &info, &size, NULL, 0) != 0 || size != sizeof(info)
        || info.kp_proc.p_pid != pid) return -1;
    return info.kp_proc.p_stat == SZOMB || (info.kp_proc.p_flag & P_WEXIT) != 0 ? 1 : 0;
}

/* The path the process was started with (KERN_PROCARGS2's exec path): what
 * its parent passed to execve, possibly relative, possibly since deleted,
 * and kept in the process's own writable memory. A hint, never proof.
 * 0 = written, -1 = unreadable. */
int micropod_process_exec_path(pid_t pid, char *path, int capacity) {
    int limit[] = { CTL_KERN, KERN_ARGMAX };
    int maximum = 0;
    size_t size = sizeof(maximum);
    if (pid <= 0 || capacity <= 1 || sysctl(limit, 2, &maximum, &size, NULL, 0) != 0 || maximum <= 0) return -1;
    char *buffer = malloc((size_t)maximum);
    if (buffer == NULL) return -1;
    int query[] = { CTL_KERN, KERN_PROCARGS2, pid };
    size = (size_t)maximum;
    if (sysctl(query, 3, buffer, &size, NULL, 0) != 0 || size <= sizeof(int)) {
        free(buffer);
        return -1;
    }
    const char *start = buffer + sizeof(int);
    size_t available = size - sizeof(int);
    size_t length = strnlen(start, available);
    if (length == 0 || length == available || length >= (size_t)capacity) {
        free(buffer);
        return -1;
    }
    memcpy(path, start, length);
    path[length] = 0;
    free(buffer);
    return 0;
}

int micropod_spawn_pty(char *const argv[], char *const envp[], const char *cwd, int *master_out) {
    int master = -1, slave = -1;
    if (openpty(&master, &slave, NULL, NULL, NULL) < 0) {
        return -1;
    }

    pid_t pid = fork();
    if (pid < 0) {
        close(master);
        close(slave);
        return -1;
    }

    if (pid == 0) {
        /* Child: detach from session and claim the pty as controlling terminal. */
        if (setsid() < 0) _exit(127);
        if (ioctl(slave, TIOCSCTTY, 0) < 0) _exit(127);
        dup2(slave, STDIN_FILENO);
        dup2(slave, STDOUT_FILENO);
        dup2(slave, STDERR_FILENO);
        if (slave > STDERR_FILENO) close(slave);
        close(master);
        if (cwd != NULL && cwd[0] != '\0' && chdir(cwd) != 0) _exit(127);
        execve(argv[0], argv, envp);
        _exit(127);
    }

    close(slave);
    *master_out = master;
    return (int)pid;
}
