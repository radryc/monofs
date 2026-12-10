/* SPDX-License-Identifier: GPL-2.0-only */

#ifndef MONOFS_KMOD_MONOFS_H
#define MONOFS_KMOD_MONOFS_H

#include <linux/atomic.h>
#include <linux/dcache.h>
#include <linux/fs.h>
#include <linux/fs_context.h>
#include <linux/fs_parser.h>
#include <linux/jiffies.h>
#include <linux/kobject.h>
#include <linux/mutex.h>
#include <linux/net.h>
#include <linux/types.h>
#include <linux/version.h>

#if LINUX_VERSION_CODE < KERNEL_VERSION(6, 8, 0)
#error "monofs-kmod requires Linux 6.8 or newer"
#endif

struct net;

#define MONOFS_NAME "monofs"
#define MONOFS_MAGIC 0x6d6f6e6f

#define MONOFS_ROOT_INO 1
#define MONOFS_CONTROL_INO 2
#define MONOFS_STATUS_INO 3

#define MONOFS_NATIVE_OBJECT_ID_LEN 16
#define MONOFS_NATIVE_MAX_FRAME_BYTES (1U << 20)
#define MONOFS_NATIVE_MAX_READ_BYTES (256U << 10)
#define MONOFS_NATIVE_DEFAULT_TIMEOUT_MS 15000U
#define MONOFS_NATIVE_DEFAULT_ENTRY_TTL_MS 1000U
#define MONOFS_NATIVE_DEFAULT_ATTR_TTL_MS 1000U
#define MONOFS_NATIVE_DEFAULT_DIR_TTL_MS 1000U
#define MONOFS_NATIVE_DEFAULT_ROUTE_TTL_MS 30000U

/*
 * The native gateway is a read-only namespace. Writes are expected to go to
 * an overlayfs upper layer layered on top of this mount.
 */
enum monofs_inode_kind {
	MONOFS_INODE_NONE = 0,
	MONOFS_INODE_ROOT,
	MONOFS_INODE_CONTROL_DIR,
	MONOFS_INODE_STATUS_FILE,
	MONOFS_INODE_REMOTE_DIR,
	MONOFS_INODE_REMOTE_FILE,
};

struct monofs_mount_opts {
	char *gateway;
	char *auth_token;
	u32 attr_ttl_ms;
	u32 entry_ttl_ms;
	u32 dir_ttl_ms;
	u32 timeout_ms;
	bool debug;
};

struct monofs_native_attr {
	u64 ino;
	u32 mode;
	u64 size;
	u64 blocks;
	s64 mtime;
	s64 atime;
	s64 ctime;
	u32 nlink;
	u32 uid;
	u32 gid;
};

struct monofs_native_lookup_reply {
	bool found;
	u32 entry_ttl_ms;
	u8 object_id[MONOFS_NATIVE_OBJECT_ID_LEN];
	struct monofs_native_attr attr;
};

struct monofs_native_getattr_reply {
	bool found;
	u32 attr_ttl_ms;
	struct monofs_native_attr attr;
};

struct monofs_native_readdir_entry {
	char *name;
	u8 object_id[MONOFS_NATIVE_OBJECT_ID_LEN];
	u64 ino;
	u32 mode;
};

struct monofs_native_readdir_reply {
	u32 dir_ttl_ms;
	u64 next_cookie;
	bool eof;
	u32 entry_count;
	struct monofs_native_readdir_entry *entries;
};

struct monofs_native_statfs_reply {
	u64 blocks;
	u64 bfree;
	u64 bavail;
	u64 files;
	u64 ffree;
	u32 bsize;
	u32 frsize;
	u32 name_len;
};

struct monofs_fs_info {
	struct monofs_mount_opts mount_opts;
	u64 cluster_version;

	/* Native session state. All fields below native_lock are protected by it. */
	u64 native_session_id;
	u64 native_next_request_id;
	u64 native_namespace_generation;
	/* Local epoch, bumped on every reconnect. Folds server restarts, where the
	 * server generation can reset to a previously seen value, into a local
	 * cache tag. */
	u64 native_epoch;
	u8 native_root_object_id[MONOFS_NATIVE_OBJECT_ID_LEN];
	u32 native_entry_ttl_ms;
	u32 native_attr_ttl_ms;
	u32 native_dir_ttl_ms;
	u32 native_route_ttl_ms;
	u32 native_max_read_bytes;
	u32 native_max_frame_bytes;
	bool native_connected;
	struct socket *native_sock;
	/* Network namespace pinned at mount time, so reconnects triggered by a
	 * reader in another namespace still reach the same gateway. */
	struct net *native_net;
	struct mutex native_lock;
	struct monofs_native_attr native_root_attr;

	/* Cached PING result, used by dentry revalidation. */
	u64 native_ping_generation;
	unsigned long native_ping_expires;
	u64 native_reconnect_count;
	u64 native_io_error_count;

	/*
	 * Sysfs session interface. The kmod never tracks overlay writes (the
	 * overlay upper is a separate filesystem), so this surface only
	 * publishes the overlay location plus request telemetry. Userspace
	 * (monofs-session) walks the overlay itself to build commits.
	 */
	struct kobject sysfs_kobj;
	bool sysfs_registered;
	struct mutex sysfs_lock;
	char *overlay_path;
	u64 session_generation;
	u64 session_started_unix;
	u64 mounted_unix;
	atomic64_t stat_requests;
	atomic64_t stat_ping;
	atomic64_t stat_lookup;
	atomic64_t stat_getattr;
	atomic64_t stat_readdir;
	atomic64_t stat_statfs;
	atomic64_t stat_open;
	atomic64_t stat_read;
	atomic64_t stat_close;
	atomic64_t stat_bytes_read;
};

struct monofs_inode_ctx {
	enum monofs_inode_kind kind;
	char *path;
	u8 object_id[MONOFS_NATIVE_OBJECT_ID_LEN];
	bool has_object_id;
	u64 generation;
	u64 epoch;
	unsigned long attr_expires;
	u64 read_handle;
	bool has_read_handle;
	struct mutex read_handle_lock;
};

extern const struct fs_parameter_spec monofs_fs_parameters[];
extern struct file_system_type monofs_fs_type;
extern const struct dentry_operations monofs_dentry_operations;
extern const struct inode_operations monofs_dir_inode_operations;
extern const struct inode_operations monofs_file_inode_operations;
extern const struct file_operations monofs_dir_operations;
extern const struct file_operations monofs_control_file_operations;
extern const struct file_operations monofs_remote_file_operations;
extern const struct address_space_operations monofs_remote_aops;

int monofs_init_fs_context(struct fs_context *fc);
int monofs_fill_super(struct super_block *sb, struct fs_context *fc);
void monofs_kill_sb(struct super_block *sb);
void monofs_free_fs_info(struct monofs_fs_info *fsi);
struct inode *monofs_get_inode(struct super_block *sb,
			       const struct inode *dir,
			       umode_t mode,
			       u64 ino,
			       enum monofs_inode_kind kind,
			       const char *path,
			       const u8 *object_id);
void monofs_apply_native_attr(struct inode *inode,
			      const struct monofs_native_attr *attr);
int monofs_getattr(struct mnt_idmap *idmap, const struct path *path,
		   struct kstat *stat, u32 request_mask, unsigned int flags);

int monofs_native_mount(struct monofs_fs_info *fsi);
void monofs_native_disconnect(struct monofs_fs_info *fsi);
int monofs_native_lookup(struct monofs_fs_info *fsi,
			 const u8 parent_object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
			 const char *parent_path,
			 const char *name,
			 struct monofs_native_lookup_reply *reply);
int monofs_native_getattr(struct monofs_fs_info *fsi,
			  const u8 object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
			  const char *path,
			  struct monofs_native_getattr_reply *reply);
int monofs_native_readdir(struct monofs_fs_info *fsi,
			  const u8 dir_object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
			  const char *path,
			  u64 cookie,
			  u32 max_entries,
			  u32 max_bytes,
			  struct monofs_native_readdir_reply *reply);
void monofs_native_readdir_free(struct monofs_native_readdir_reply *reply);
int monofs_native_statfs(struct monofs_fs_info *fsi,
			 struct monofs_native_statfs_reply *reply);
int monofs_native_generation(struct monofs_fs_info *fsi, u64 *generation);
int monofs_native_open(struct monofs_fs_info *fsi,
		       const u8 object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
		       const char *path,
		       u64 *handle_id,
		       struct monofs_native_attr *attr);
int monofs_native_read(struct monofs_fs_info *fsi,
		       u64 handle_id,
		       const char *path,
		       u64 offset,
		       u32 length,
		       void *data,
		       u32 *bytes_read,
		       bool *eof);
int monofs_native_close(struct monofs_fs_info *fsi, u64 handle_id);

int monofs_sysfs_init(void);
void monofs_sysfs_exit(void);
int monofs_sysfs_register(struct monofs_fs_info *fsi);
void monofs_sysfs_unregister(struct monofs_fs_info *fsi);

static inline struct monofs_fs_info *monofs_fsi_from_kobj(const struct kobject *kobj)
{
	return container_of(kobj, struct monofs_fs_info, sysfs_kobj);
}

static inline bool monofs_native_connected(const struct monofs_fs_info *fsi)
{
	return fsi && READ_ONCE(fsi->native_connected);
}

static inline bool monofs_native_epoch_current(const struct monofs_fs_info *fsi,
					       const struct monofs_inode_ctx *ctx)
{
	return fsi && ctx && READ_ONCE(ctx->epoch) == READ_ONCE(fsi->native_epoch);
}

static inline struct monofs_inode_ctx *monofs_inode_ctx(const struct inode *inode)
{
	return inode->i_private;
}

static inline enum monofs_inode_kind monofs_inode_kind(const struct inode *inode)
{
	struct monofs_inode_ctx *ctx = monofs_inode_ctx(inode);

	return ctx ? ctx->kind : MONOFS_INODE_NONE;
}

static inline bool monofs_is_remote_kind(enum monofs_inode_kind kind)
{
	return kind == MONOFS_INODE_ROOT ||
	       kind == MONOFS_INODE_REMOTE_DIR ||
	       kind == MONOFS_INODE_REMOTE_FILE;
}

#endif /* MONOFS_KMOD_MONOFS_H */
