// SPDX-License-Identifier: GPL-2.0-only

#include <linux/errno.h>
#include <linux/fs_context.h>
#include <linux/fs_parser.h>
#include <linux/slab.h>
#include <linux/string.h>

#include "monofs.h"

enum monofs_param {
	Opt_gateway,
	Opt_auth_token,
	Opt_overlay,
	Opt_attr_ttl_ms,
	Opt_entry_ttl_ms,
	Opt_dir_ttl_ms,
	Opt_timeout_ms,
	Opt_debug,
};

const struct fs_parameter_spec monofs_fs_parameters[] = {
	fsparam_string("gateway", Opt_gateway),
	fsparam_string("auth_token", Opt_auth_token),
	fsparam_string("overlay", Opt_overlay),
	fsparam_u32("attr_ttl_ms", Opt_attr_ttl_ms),
	fsparam_u32("entry_ttl_ms", Opt_entry_ttl_ms),
	fsparam_u32("dir_ttl_ms", Opt_dir_ttl_ms),
	fsparam_u32("timeout_ms", Opt_timeout_ms),
	fsparam_flag("debug", Opt_debug),
	{}
};

static int monofs_parse_param(struct fs_context *fc, struct fs_parameter *param)
{
	struct monofs_fs_info *fsi = fc->s_fs_info;
	struct fs_parse_result result;
	char *value;
	int opt;

	opt = fs_parse(fc, monofs_fs_parameters, param, &result);
	if (opt == -ENOPARAM)
		return vfs_parse_fs_param_source(fc, param);
	if (opt < 0)
		return opt;

	switch (opt) {
	case Opt_gateway:
		value = kstrdup(param->string, GFP_KERNEL);
		if (!value)
			return -ENOMEM;
		kfree(fsi->mount_opts.gateway);
		fsi->mount_opts.gateway = value;
		break;
	case Opt_auth_token:
		value = kstrdup(param->string, GFP_KERNEL);
		if (!value)
			return -ENOMEM;
		kfree(fsi->mount_opts.auth_token);
		fsi->mount_opts.auth_token = value;
		break;
	case Opt_overlay:
		value = kstrdup(param->string, GFP_KERNEL);
		if (!value)
			return -ENOMEM;
		if (value[0] != '/') {
			kfree(value);
			return invalfc(fc, "overlay must be an absolute path");
		}
		kfree(fsi->overlay_path);
		fsi->overlay_path = value;
		break;
	case Opt_attr_ttl_ms:
		fsi->mount_opts.attr_ttl_ms = result.uint_32;
		break;
	case Opt_entry_ttl_ms:
		fsi->mount_opts.entry_ttl_ms = result.uint_32;
		break;
	case Opt_dir_ttl_ms:
		fsi->mount_opts.dir_ttl_ms = result.uint_32;
		break;
	case Opt_timeout_ms:
		if (result.uint_32 < 1000 || result.uint_32 > 300000)
			return invalfc(fc, "timeout_ms must be between 1000 and 300000");
		fsi->mount_opts.timeout_ms = result.uint_32;
		break;
	case Opt_debug:
		fsi->mount_opts.debug = true;
		break;
	default:
		return invalfc(fc, "Unsupported parameter '%s'", param->key);
	}

	return 0;
}

static int monofs_get_tree(struct fs_context *fc)
{
	struct monofs_fs_info *fsi = fc->s_fs_info;

	if (!fsi->mount_opts.gateway && fc->source &&
	    strcmp(fc->source, "none") && strcmp(fc->source, "monofs")) {
		fsi->mount_opts.gateway = kstrdup(fc->source, GFP_KERNEL);
		if (!fsi->mount_opts.gateway)
			return -ENOMEM;
	}

	return get_tree_nodev(fc, monofs_fill_super);
}

static void monofs_free_fc(struct fs_context *fc)
{
	struct monofs_fs_info *fsi = fc->s_fs_info;

	if (!fsi)
		return;

	monofs_free_fs_info(fsi);
	kfree(fsi);
	fc->s_fs_info = NULL;
}

static const struct fs_context_operations monofs_context_ops = {
	.free		= monofs_free_fc,
	.parse_param	= monofs_parse_param,
	.get_tree	= monofs_get_tree,
};

int monofs_init_fs_context(struct fs_context *fc)
{
	struct monofs_fs_info *fsi;

	fsi = kzalloc(sizeof(*fsi), GFP_KERNEL);
	if (!fsi)
		return -ENOMEM;

	/*
	 * TTLs stay zero until either the mount options or the gateway set them,
	 * so the server-negotiated values win by default.
	 */
	fsi->mount_opts.timeout_ms = MONOFS_NATIVE_DEFAULT_TIMEOUT_MS;
	fsi->native_max_frame_bytes = MONOFS_NATIVE_MAX_FRAME_BYTES;
	fsi->native_max_read_bytes = MONOFS_NATIVE_MAX_READ_BYTES;
	mutex_init(&fsi->native_lock);
	mutex_init(&fsi->sysfs_lock);
	fc->s_fs_info = fsi;
	fc->ops = &monofs_context_ops;
	/* The native namespace is immutable; writes belong to an overlay. */
	fc->sb_flags |= SB_RDONLY;

	return 0;
}
