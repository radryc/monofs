// SPDX-License-Identifier: GPL-2.0-only

#include <linux/dcache.h>
#include <linux/errno.h>
#include <linux/fs.h>
#include <linux/jiffies.h>
#include <linux/kernel.h>
#include <linux/namei.h>
#include <linux/slab.h>
#include <linux/string.h>

#include "monofs.h"

struct monofs_synth_entry {
	const char *name;
	u64 ino;
	unsigned int d_type;
	enum monofs_inode_kind kind;
	umode_t mode;
};

static const struct monofs_synth_entry monofs_root_entries[] = {
	{
		.name = ".monofs",
		.ino = MONOFS_CONTROL_INO,
		.d_type = DT_DIR,
		.kind = MONOFS_INODE_CONTROL_DIR,
		.mode = S_IFDIR | 0555,
	},
};

static const struct monofs_synth_entry monofs_control_entries[] = {
	{
		.name = "status",
		.ino = MONOFS_STATUS_INO,
		.d_type = DT_REG,
		.kind = MONOFS_INODE_STATUS_FILE,
		.mode = S_IFREG | 0444,
	},
};

static const struct monofs_synth_entry *
monofs_get_dir_entries(enum monofs_inode_kind kind, size_t *count)
{
	switch (kind) {
	case MONOFS_INODE_ROOT:
		*count = ARRAY_SIZE(monofs_root_entries);
		return monofs_root_entries;
	case MONOFS_INODE_CONTROL_DIR:
		*count = ARRAY_SIZE(monofs_control_entries);
		return monofs_control_entries;
	default:
		*count = 0;
		return NULL;
	}
}

static const struct monofs_synth_entry *
monofs_find_child(enum monofs_inode_kind kind, const struct qstr *name)
{
	const struct monofs_synth_entry *entries;
	size_t count, i;

	entries = monofs_get_dir_entries(kind, &count);
	for (i = 0; i < count; i++) {
		if (strlen(entries[i].name) != name->len)
			continue;
		if (!memcmp(entries[i].name, name->name, name->len))
			return &entries[i];
	}

	return NULL;
}

static unsigned int monofs_mode_to_dtype(u32 mode)
{
	switch (mode & S_IFMT) {
	case S_IFDIR:
		return DT_DIR;
	case S_IFREG:
		return DT_REG;
	default:
		return DT_UNKNOWN;
	}
}

/*
 * Stable inode numbers derived from the namespace path. The backend's inode
 * numbers are local to a node, so they can collide across a merged namespace;
 * the path hash cannot (FNV-1a 64-bit).
 */
static u64 monofs_namespace_ino(const char *path)
{
	u64 hash = 14695981039346656037ULL;

	while (*path) {
		hash ^= (unsigned char)*path;
		hash *= 1099511628211ULL;
		path++;
	}

	if (hash <= 15)
		hash += 16;
	return hash;
}

static unsigned long monofs_ttl_jiffies(u32 ttl_ms, u32 fallback_ms)
{
	if (!ttl_ms)
		ttl_ms = fallback_ms;
	if (!ttl_ms)
		ttl_ms = MONOFS_NATIVE_DEFAULT_ENTRY_TTL_MS;
	return msecs_to_jiffies(ttl_ms);
}

static void monofs_attach_dentry(struct dentry *dentry,
				 struct monofs_fs_info *fsi)
{
	u32 ttl_ms = fsi ? fsi->native_entry_ttl_ms : 0;

	d_set_d_op(dentry, &monofs_dentry_operations);
	dentry->d_time = jiffies +
			 monofs_ttl_jiffies(ttl_ms,
					    MONOFS_NATIVE_DEFAULT_ENTRY_TTL_MS);
}

static int monofs_d_revalidate(struct dentry *dentry, unsigned int flags)
{
	struct inode *inode = d_inode(dentry);
	struct monofs_inode_ctx *ctx = inode ? monofs_inode_ctx(inode) : NULL;
	struct monofs_fs_info *fsi = dentry->d_sb->s_fs_info;
	u64 generation;
	int ret;

	if (flags & LOOKUP_RCU)
		return -ECHILD;

	if (!monofs_native_connected(fsi))
		return 1;

	if (time_before(jiffies, dentry->d_time))
		return 1;

	ret = monofs_native_generation(fsi, &generation);
	if (ret) {
		/*
		 * Keep serving the cached namespace when the gateway is
		 * temporarily unreachable; a reconnect will bump the epoch and
		 * invalidate this entry on the next successful PING.
		 */
		dentry->d_time = jiffies +
				 monofs_ttl_jiffies(fsi->native_entry_ttl_ms,
						    MONOFS_NATIVE_DEFAULT_ENTRY_TTL_MS);
		return 1;
	}

	if (!inode)
		return 0;

	if (dentry == dentry->d_sb->s_root) {
		if (ctx) {
			ctx->generation = generation;
			ctx->epoch = fsi->native_epoch;
			ctx->attr_expires = jiffies +
					    monofs_ttl_jiffies(fsi->native_attr_ttl_ms,
							       MONOFS_NATIVE_DEFAULT_ATTR_TTL_MS);
		}
		dentry->d_time = jiffies +
				 monofs_ttl_jiffies(fsi->native_entry_ttl_ms,
						    MONOFS_NATIVE_DEFAULT_ENTRY_TTL_MS);
		return 1;
	}

	if (!ctx)
		return 1;

	if (!monofs_native_epoch_current(fsi, ctx))
		return 0;
	if (ctx->has_object_id && ctx->generation != generation)
		return 0;

	ctx->generation = generation;
	dentry->d_time = jiffies +
			 monofs_ttl_jiffies(fsi->native_entry_ttl_ms,
					    MONOFS_NATIVE_DEFAULT_ENTRY_TTL_MS);
	return 1;
}

const struct dentry_operations monofs_dentry_operations = {
	.d_revalidate = monofs_d_revalidate,
};

static int monofs_refresh_attr(struct inode *inode)
{
	struct monofs_inode_ctx *ctx = monofs_inode_ctx(inode);
	struct monofs_fs_info *fsi = inode->i_sb->s_fs_info;
	struct monofs_native_getattr_reply reply;
	unsigned long ttl;
	int ret;

	if (!ctx || !ctx->has_object_id || !monofs_is_remote_kind(ctx->kind))
		return 0;
	if (!monofs_native_connected(fsi))
		return 0;
	if (time_before(jiffies, ctx->attr_expires))
		return 0;

	ret = monofs_native_getattr(fsi, ctx->object_id, ctx->path, &reply);
	if (ret == -ESTALE || ret == -ENOENT) {
		/*
		 * The inode is stale. Let dentry revalidation drop it; keep the
		 * cached attributes instead of failing a concurrent stat(2), and
		 * back off briefly so a still-open stale file does not hammer the
		 * gateway.
		 */
		ctx->attr_expires = jiffies + msecs_to_jiffies(1000);
		return 0;
	}
	if (ret) {
		ctx->attr_expires = jiffies + msecs_to_jiffies(1000);
		return 0;
	}

	if (!reply.found) {
		ctx->attr_expires = jiffies + msecs_to_jiffies(1000);
		return 0;
	}

	monofs_apply_native_attr(inode, &reply.attr);
	if (ctx->kind == MONOFS_INODE_ROOT)
		inode->i_ino = MONOFS_ROOT_INO;
	ttl = monofs_ttl_jiffies(reply.attr_ttl_ms,
				 fsi->native_attr_ttl_ms);
	ctx->attr_expires = jiffies + ttl;
	ctx->generation = READ_ONCE(fsi->native_namespace_generation);
	ctx->epoch = READ_ONCE(fsi->native_epoch);
	return 0;
}

int monofs_getattr(struct mnt_idmap *idmap, const struct path *path,
		   struct kstat *stat, u32 request_mask, unsigned int flags)
{
	struct inode *inode = d_inode(path->dentry);
	int ret;

	(void)flags;
	ret = monofs_refresh_attr(inode);
	if (ret)
		return ret;

	generic_fillattr(idmap, request_mask, inode, stat);
	return 0;
}

static int monofs_emit_remote_children(struct dir_context *ctx,
				       struct monofs_fs_info *fsi,
				       const char *parent_path,
				       const u8 object_id[MONOFS_NATIVE_OBJECT_ID_LEN],
				       u64 start_cookie)
{
	struct monofs_native_readdir_reply reply;
	u64 cookie = start_cookie;
	int ret;

	for (;;) {
		u32 i;

		memset(&reply, 0, sizeof(reply));
		ret = monofs_native_readdir(fsi, object_id, parent_path, cookie,
					    256, 0, &reply);
		if (ret)
			return ret;

		for (i = 0; i < reply.entry_count; i++) {
			struct monofs_native_readdir_entry *entry =
				&reply.entries[i];
			char *child_path;
			u64 ino;

			/* .monofs is a synthetic control directory owned by the
			 * kmod. Count the position so a partial getdents() buffer
			 * does not re-fetch an already emitted entry. */
			if (!parent_path[0] && !strcmp(entry->name, ".monofs")) {
				ctx->pos++;
				continue;
			}

			child_path = parent_path[0] ?
				     kasprintf(GFP_KERNEL, "%s/%s", parent_path,
					       entry->name) :
				     kstrdup(entry->name, GFP_KERNEL);
			if (!child_path) {
				monofs_native_readdir_free(&reply);
				return -ENOMEM;
			}
			ino = monofs_namespace_ino(child_path);
			kfree(child_path);

			if (!dir_emit(ctx, entry->name, strlen(entry->name),
				      ino, monofs_mode_to_dtype(entry->mode))) {
				monofs_native_readdir_free(&reply);
				return 0;
			}
			ctx->pos++;
		}

		if (reply.eof || reply.entry_count == 0 ||
		    reply.next_cookie <= cookie) {
			monofs_native_readdir_free(&reply);
			return 0;
		}
		cookie = reply.next_cookie;
		monofs_native_readdir_free(&reply);
	}
}

static int monofs_iterate_shared(struct file *file, struct dir_context *ctx)
{
	struct inode *inode = file_inode(file);
	struct monofs_inode_ctx *ictx = monofs_inode_ctx(inode);
	struct monofs_fs_info *fsi = inode->i_sb->s_fs_info;
	enum monofs_inode_kind kind = monofs_inode_kind(inode);
	const struct monofs_synth_entry *entries;
	size_t count, index;
	u64 static_count;
	int ret;

	if (!ictx)
		return -EIO;

	entries = monofs_get_dir_entries(kind, &count);
	if (!entries && kind != MONOFS_INODE_ROOT &&
	    kind != MONOFS_INODE_CONTROL_DIR && kind != MONOFS_INODE_REMOTE_DIR)
		return -ENOTDIR;

	if (!dir_emit_dots(file, ctx))
		return 0;

	for (index = ctx->pos >= 2 ? ctx->pos - 2 : 0; index < count; index++) {
		if (!dir_emit(ctx, entries[index].name,
			      strlen(entries[index].name), entries[index].ino,
			      entries[index].d_type))
			return 0;
		ctx->pos++;
	}

	static_count = count;

	if ((kind == MONOFS_INODE_ROOT || kind == MONOFS_INODE_REMOTE_DIR) &&
	    monofs_native_connected(fsi) && ictx->has_object_id) {
		u64 skip = ctx->pos >= 2 + static_count ?
			   ctx->pos - 2 - static_count : 0;

		ret = monofs_emit_remote_children(ctx, fsi, ictx->path,
						  ictx->object_id, skip);
		if (ret)
			return ret;
		ictx->generation = READ_ONCE(fsi->native_namespace_generation);
		ictx->epoch = READ_ONCE(fsi->native_epoch);
		ictx->attr_expires = jiffies +
				     monofs_ttl_jiffies(fsi->native_attr_ttl_ms,
							MONOFS_NATIVE_DEFAULT_ATTR_TTL_MS);
		file->f_path.dentry->d_time =
			jiffies + monofs_ttl_jiffies(fsi->native_entry_ttl_ms,
						     MONOFS_NATIVE_DEFAULT_ENTRY_TTL_MS);
	}

	return 0;
}

static ssize_t monofs_control_read(struct file *file, char __user *buf,
				   size_t len, loff_t *ppos)
{
	struct inode *inode = file_inode(file);
	struct monofs_fs_info *fsi = inode->i_sb->s_fs_info;
	struct monofs_inode_ctx *ctx = monofs_inode_ctx(inode);
	char *content;
	ssize_t ret;

	if (!ctx)
		return -EIO;

	switch (ctx->kind) {
	case MONOFS_INODE_STATUS_FILE:
		content = kasprintf(GFP_KERNEL,
				    "filesystem=%s\n"
				    "gateway=%s\n"
				    "cluster_version=%llu\n"
				    "namespace_generation=%llu\n"
				    "native_epoch=%llu\n"
				    "native_connected=%u\n"
				    "native_session_id=%llu\n"
				    "reconnect_count=%llu\n"
				    "io_error_count=%llu\n"
				    "auth_token=%s\n"
				    "entry_ttl_ms=%u\n"
				    "attr_ttl_ms=%u\n"
				    "dir_ttl_ms=%u\n"
				    "route_ttl_ms=%u\n"
				    "timeout_ms=%u\n"
				    "max_read_bytes=%u\n"
				    "max_frame_bytes=%u\n"
				    "debug=%u\n",
				    MONOFS_NAME,
				    fsi->mount_opts.gateway ?
				    fsi->mount_opts.gateway : "<unset>",
				    (unsigned long long)fsi->cluster_version,
				    (unsigned long long)fsi->native_namespace_generation,
				    (unsigned long long)fsi->native_epoch,
				    monofs_native_connected(fsi),
				    (unsigned long long)fsi->native_session_id,
				    (unsigned long long)fsi->native_reconnect_count,
				    (unsigned long long)fsi->native_io_error_count,
				    fsi->mount_opts.auth_token ? "<set>" : "<unset>",
				    fsi->native_entry_ttl_ms,
				    fsi->native_attr_ttl_ms,
				    fsi->native_dir_ttl_ms,
				    fsi->native_route_ttl_ms,
				    fsi->mount_opts.timeout_ms,
				    fsi->native_max_read_bytes,
				    fsi->native_max_frame_bytes,
				    fsi->mount_opts.debug);
		break;
	default:
		return -EINVAL;
	}

	if (!content)
		return -ENOMEM;

	i_size_write(inode, strlen(content));
	ret = simple_read_from_buffer(buf, len, ppos, content, strlen(content));
	kfree(content);
	return ret;
}

static struct dentry *monofs_lookup(struct inode *dir, struct dentry *dentry,
				    unsigned int flags)
{
	struct monofs_inode_ctx *parent_ctx = monofs_inode_ctx(dir);
	struct monofs_fs_info *fsi = dir->i_sb->s_fs_info;
	const struct monofs_synth_entry *entry;
	char *candidate_path = NULL;
	struct inode *inode;
	int ret;

	(void)flags;

	if (!parent_ctx)
		return ERR_PTR(-EIO);
	if (dentry->d_name.len > NAME_MAX)
		return ERR_PTR(-ENAMETOOLONG);

	if (parent_ctx->kind == MONOFS_INODE_ROOT ||
	    parent_ctx->kind == MONOFS_INODE_CONTROL_DIR) {
		entry = monofs_find_child(parent_ctx->kind, &dentry->d_name);
		if (entry) {
			monofs_attach_dentry(dentry, fsi);
			inode = monofs_get_inode(dir->i_sb, dir, entry->mode,
						 entry->ino, entry->kind,
						 entry->name, NULL);
			if (!inode)
				return ERR_PTR(-ENOMEM);
			d_add(dentry, inode);
			return NULL;
		}
	}

	if (parent_ctx->kind != MONOFS_INODE_ROOT &&
	    parent_ctx->kind != MONOFS_INODE_REMOTE_DIR) {
		monofs_attach_dentry(dentry, fsi);
		d_add(dentry, NULL);
		return NULL;
	}

	if (!monofs_native_connected(fsi) || !parent_ctx->has_object_id) {
		monofs_attach_dentry(dentry, fsi);
		d_add(dentry, NULL);
		return NULL;
	}

	candidate_path = parent_ctx->path[0] ?
			 kasprintf(GFP_KERNEL, "%s/%.*s", parent_ctx->path,
				   dentry->d_name.len, dentry->d_name.name) :
			 kasprintf(GFP_KERNEL, "%.*s", dentry->d_name.len,
				   dentry->d_name.name);
	if (!candidate_path)
		return ERR_PTR(-ENOMEM);

	{
		struct monofs_native_lookup_reply reply;
		enum monofs_inode_kind child_kind;
		umode_t child_mode;
		u64 ino;

		ret = monofs_native_lookup(fsi, parent_ctx->object_id,
					   parent_ctx->path, candidate_path +
					   (parent_ctx->path[0] ?
					    strlen(parent_ctx->path) + 1 : 0),
					   &reply);
		monofs_attach_dentry(dentry, fsi);
		if (ret) {
			kfree(candidate_path);
			if (ret == -ENOENT) {
				d_add(dentry, NULL);
				return NULL;
			}
			return ERR_PTR(ret);
		}
		if (!reply.found) {
			kfree(candidate_path);
			d_add(dentry, NULL);
			return NULL;
		}

		child_mode = reply.attr.mode;
		if (!(child_mode & S_IFMT))
			child_mode |= S_IFREG;
		child_kind = (child_mode & S_IFMT) == S_IFDIR ?
			     MONOFS_INODE_REMOTE_DIR : MONOFS_INODE_REMOTE_FILE;
		ino = monofs_namespace_ino(candidate_path);
		inode = monofs_get_inode(dir->i_sb, dir, child_mode, ino,
					 child_kind, candidate_path,
					 reply.object_id);
		kfree(candidate_path);
		if (!inode)
			return ERR_PTR(-ENOMEM);
		monofs_apply_native_attr(inode, &reply.attr);
		monofs_inode_ctx(inode)->attr_expires =
			jiffies + monofs_ttl_jiffies(reply.entry_ttl_ms,
						     fsi->native_attr_ttl_ms);
		d_add(dentry, inode);
	}
	return NULL;
}

const struct inode_operations monofs_dir_inode_operations = {
	.lookup = monofs_lookup,
	.getattr = monofs_getattr,
};

const struct inode_operations monofs_file_inode_operations = {
	.getattr = monofs_getattr,
};

const struct file_operations monofs_dir_operations = {
	.llseek = generic_file_llseek,
	.read = generic_read_dir,
	.iterate_shared = monofs_iterate_shared,
};

const struct file_operations monofs_control_file_operations = {
	.open = simple_open,
	.read = monofs_control_read,
	.llseek = default_llseek,
};
