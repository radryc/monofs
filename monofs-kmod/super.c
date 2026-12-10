// SPDX-License-Identifier: GPL-2.0-only

#include <linux/dcache.h>
#include <linux/fs.h>
#include <linux/jiffies.h>
#include <linux/kernel.h>
#include <linux/pagemap.h>
#include <linux/seq_file.h>
#include <linux/slab.h>
#include <linux/statfs.h>
#include <linux/timekeeping.h>
#include <net/net_namespace.h>

#include "monofs.h"

static void monofs_evict_inode(struct inode *inode);
static int monofs_statfs(struct dentry *dentry, struct kstatfs *buf);

static int monofs_show_options(struct seq_file *m, struct dentry *root)
{
	struct monofs_fs_info *fsi = root->d_sb->s_fs_info;

	if (fsi->mount_opts.gateway)
		seq_show_option(m, "gateway", fsi->mount_opts.gateway);
	if (fsi->overlay_path)
		seq_show_option(m, "overlay", fsi->overlay_path);
	if (fsi->mount_opts.attr_ttl_ms)
		seq_printf(m, ",attr_ttl_ms=%u", fsi->mount_opts.attr_ttl_ms);
	if (fsi->mount_opts.entry_ttl_ms)
		seq_printf(m, ",entry_ttl_ms=%u", fsi->mount_opts.entry_ttl_ms);
	if (fsi->mount_opts.dir_ttl_ms)
		seq_printf(m, ",dir_ttl_ms=%u", fsi->mount_opts.dir_ttl_ms);
	if (fsi->mount_opts.timeout_ms)
		seq_printf(m, ",timeout_ms=%u", fsi->mount_opts.timeout_ms);
	if (fsi->cluster_version)
		seq_printf(m, ",cluster_version=%llu",
			   (unsigned long long)fsi->cluster_version);
	if (fsi->mount_opts.debug)
		seq_puts(m, ",debug");

	return 0;
}

static const struct super_operations monofs_super_ops = {
	.evict_inode	= monofs_evict_inode,
	.statfs		= monofs_statfs,
	.show_options	= monofs_show_options,
};

static void monofs_evict_inode(struct inode *inode)
{
	struct monofs_inode_ctx *ctx = monofs_inode_ctx(inode);
	struct monofs_fs_info *fsi = inode->i_sb->s_fs_info;

	truncate_inode_pages_final(&inode->i_data);
	clear_inode(inode);

	if (!ctx)
		return;

	if (ctx->has_read_handle && monofs_native_connected(fsi))
		monofs_native_close(fsi, ctx->read_handle);
	kfree(ctx->path);
	kfree(ctx);
	inode->i_private = NULL;
}

static int monofs_statfs(struct dentry *dentry, struct kstatfs *buf)
{
	struct monofs_fs_info *fsi = dentry->d_sb->s_fs_info;
	struct monofs_native_statfs_reply reply;
	int ret;

	if (!monofs_native_connected(fsi))
		return simple_statfs(dentry, buf);

	ret = monofs_native_statfs(fsi, &reply);
	if (ret) {
		/* A transient backend failure must not make `df` fail. */
		return simple_statfs(dentry, buf);
	}

	buf->f_type = MONOFS_MAGIC;
	buf->f_bsize = reply.bsize;
	buf->f_frsize = reply.frsize;
	buf->f_blocks = reply.blocks;
	buf->f_bfree = reply.bfree;
	buf->f_bavail = reply.bavail;
	buf->f_files = reply.files;
	buf->f_ffree = reply.ffree;
	buf->f_namelen = reply.name_len;
	return 0;
}

struct inode *monofs_get_inode(struct super_block *sb,
			       const struct inode *dir,
			       umode_t mode,
			       u64 ino,
			       enum monofs_inode_kind kind,
			       const char *path,
			       const u8 *object_id)
{
	struct monofs_inode_ctx *ctx;
	struct inode *inode;
	struct monofs_fs_info *fsi = sb->s_fs_info;

	ctx = kzalloc(sizeof(*ctx), GFP_KERNEL);
	if (!ctx)
		return NULL;

	inode = new_inode(sb);
	if (!inode) {
		kfree(ctx);
		return NULL;
	}

	inode->i_ino = ino ? ino : get_next_ino();
	inode_init_owner(&nop_mnt_idmap, inode, dir, mode);
	simple_inode_init_ts(inode);

	ctx->kind = kind;
	ctx->path = kstrdup(path ? path : "", GFP_KERNEL);
	if (!ctx->path) {
		kfree(ctx);
		iput(inode);
		return NULL;
	}
	if (object_id) {
		memcpy(ctx->object_id, object_id, MONOFS_NATIVE_OBJECT_ID_LEN);
		ctx->has_object_id = true;
	}
	if (fsi) {
		ctx->generation = fsi->native_namespace_generation;
		ctx->epoch = fsi->native_epoch;
	}
	ctx->attr_expires = jiffies;
	mutex_init(&ctx->read_handle_lock);
	inode->i_private = ctx;

	switch (mode & S_IFMT) {
	case S_IFDIR:
		inode->i_op = &monofs_dir_inode_operations;
		inode->i_fop = &monofs_dir_operations;
		set_nlink(inode, 2);
		break;
	case S_IFREG:
		inode->i_op = &monofs_file_inode_operations;
		if (kind == MONOFS_INODE_STATUS_FILE)
			inode->i_fop = &monofs_control_file_operations;
		else {
			inode->i_fop = &monofs_remote_file_operations;
			inode->i_mapping->a_ops = &monofs_remote_aops;
		}
		set_nlink(inode, 1);
		break;
	default:
		inode->i_op = &monofs_file_inode_operations;
		init_special_inode(inode, mode, 0);
		break;
	}

	return inode;
}

void monofs_apply_native_attr(struct inode *inode,
			      const struct monofs_native_attr *attr)
{
	umode_t format = inode->i_mode & S_IFMT;
	u32 mode = attr->mode;

	/*
	 * Some backends store permission bits without the file-type bits. Never
	 * let that turn a regular file into a nameless inode type.
	 */
	if (!(mode & S_IFMT))
		mode = format | (mode & ~S_IFMT);

	/*
	 * A path can change type after a namespace refresh. Do not silently turn
	 * an already-open file into a directory (or vice versa); dentry
	 * revalidation will drop and re-lookup the new object.
	 */
	if (format && (mode & S_IFMT) != format)
		return;

	inode->i_mode = mode;
	if (S_ISREG(mode))
		i_size_write(inode, attr->size);
	inode_set_atime(inode, attr->atime, 0);
	inode_set_mtime(inode, attr->mtime, 0);
	inode_set_ctime(inode, attr->ctime, 0);
	set_nlink(inode, attr->nlink ? attr->nlink : (S_ISDIR(mode) ? 2 : 1));
	i_uid_write(inode, attr->uid);
	i_gid_write(inode, attr->gid);
	inode->i_blocks = (inode->i_size + 511) >> 9;
}

void monofs_free_fs_info(struct monofs_fs_info *fsi)
{
	if (!fsi)
		return;

	monofs_native_disconnect(fsi);
	if (fsi->native_net) {
		put_net(fsi->native_net);
		fsi->native_net = NULL;
	}
	kfree(fsi->mount_opts.gateway);
	fsi->mount_opts.gateway = NULL;
	kfree(fsi->mount_opts.auth_token);
	fsi->mount_opts.auth_token = NULL;
	kfree(fsi->overlay_path);
	fsi->overlay_path = NULL;
}

int monofs_fill_super(struct super_block *sb, struct fs_context *fc)
{
	struct monofs_fs_info *fsi = fc->s_fs_info;
	struct inode *inode;
	int ret;

	if (!fsi)
		return -EINVAL;

	/*
	 * get_tree_nodev() does not copy fc->s_fs_info into the superblock.
	 * Transfer ownership here; monofs_free_fc() only frees a context that
	 * still owns its private data.
	 */
	sb->s_fs_info = fsi;
	fc->s_fs_info = NULL;

	sb->s_maxbytes = MAX_LFS_FILESIZE;
	sb->s_blocksize = PAGE_SIZE;
	sb->s_blocksize_bits = PAGE_SHIFT;
	sb->s_magic = MONOFS_MAGIC;
	sb->s_op = &monofs_super_ops;
	sb->s_time_gran = 1;
	sb->s_flags |= SB_RDONLY;

	if (!fsi->mount_opts.timeout_ms)
		fsi->mount_opts.timeout_ms = MONOFS_NATIVE_DEFAULT_TIMEOUT_MS;

	fsi->mounted_unix = ktime_get_real_seconds();
	fsi->session_started_unix = fsi->mounted_unix;
	fsi->session_generation = 0;

	if (!fsi->mount_opts.gateway)
		return invalfc(fc, "gateway is required");

	ret = monofs_native_mount(fsi);
	if (ret)
		return ret;

	if (!S_ISDIR(fsi->native_root_attr.mode))
		fsi->native_root_attr.mode = S_IFDIR |
					    (fsi->native_root_attr.mode & 07777);
	if (!(fsi->native_root_attr.mode & 07777))
		fsi->native_root_attr.mode |= 0755;

	inode = monofs_get_inode(sb, NULL, fsi->native_root_attr.mode,
				 MONOFS_ROOT_INO, MONOFS_INODE_ROOT, "",
				 fsi->native_root_object_id);
	if (!inode)
		return -ENOMEM;
	monofs_apply_native_attr(inode, &fsi->native_root_attr);
	sb->s_root = d_make_root(inode);
	if (!sb->s_root)
		return -ENOMEM;
	d_set_d_op(sb->s_root, &monofs_dentry_operations);
	sb->s_root->d_time = jiffies +
			     msecs_to_jiffies(fsi->native_entry_ttl_ms);

	/*
	 * Publish the per-mount session surface under /sys/fs/monofs. This is
	 * best-effort telemetry: a failure must not make an otherwise working
	 * read-only mount fail.
	 */
	if (monofs_sysfs_register(fsi))
		pr_warn("monofs: could not register /sys/fs/monofs entry\n");

	if (fsi->mount_opts.debug)
		pr_info("monofs: mounted gateway=%s cluster_version=%llu namespace_generation=%llu entry_ttl_ms=%u attr_ttl_ms=%u dir_ttl_ms=%u timeout_ms=%u\n",
			fsi->mount_opts.gateway,
			(unsigned long long)fsi->cluster_version,
			(unsigned long long)fsi->native_namespace_generation,
			fsi->native_entry_ttl_ms,
			fsi->native_attr_ttl_ms,
			fsi->native_dir_ttl_ms,
			fsi->mount_opts.timeout_ms);

	return 0;
}

void monofs_kill_sb(struct super_block *sb)
{
	struct monofs_fs_info *fsi = sb->s_fs_info;

	/*
	 * Evict inodes first: monofs_evict_inode() closes native read handles
	 * and therefore still needs fsi and the socket.
	 */
	kill_anon_super(sb);
	monofs_sysfs_unregister(fsi);
	monofs_free_fs_info(fsi);
	kfree(fsi);
}
