// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <dlfcn.h>
#include <pthread.h>

// The runtime args the driver passes to init(). plugin_types.h needs no Python headers.
#include "plugin_types.h"

// Function pointer types, as in plugin_driver.h
typedef int (*plugin_init_func_t)(void *);
typedef int (*plugin_start_loop_func_t)(void);

// Simple no-op image lock for testing (no real image in this harness)
static pthread_mutex_t test_mutex;
void test_image_lock(void) {
    pthread_mutex_lock(&test_mutex);
}

void test_image_unlock(void) {
    pthread_mutex_unlock(&test_mutex);
}

int main() {
    printf("Testing native plugin loading...\n");

    // Create a mock runtime args structure
    plugin_runtime_args_t args;
    memset(&args, 0, sizeof(plugin_runtime_args_t));

    // Initialize with test values
    args.buffer_size = 1024;
    args.bits_per_buffer = 8;
    strcpy(args.plugin_specific_config_file_path, "./test_config.ini");

    // Create a test mutex backing the image lock
    pthread_mutex_init(&test_mutex, NULL);
    args.image_lock = test_image_lock;
    args.image_unlock = test_image_unlock;

    // Load the plugin
    void *handle = dlopen("./test_plugin.so", RTLD_LAZY);
    if (!handle) {
        fprintf(stderr, "Failed to load plugin: %s\n", dlerror());
        return 1;
    }

    printf("Plugin loaded successfully!\n");

    // Clear any existing error
    dlerror();

    // Get the init function
    plugin_init_func_t init_func = (plugin_init_func_t)dlsym(handle, "init");
    if (!init_func) {
        fprintf(stderr, "Failed to find 'init' function: %s\n", dlerror());
        dlclose(handle);
        return 1;
    }

    printf("Found 'init' function!\n");

    // Call the init function
    int result = init_func(&args);
    if (result != 0) {
        fprintf(stderr, "Plugin init failed with code: %d\n", result);
        dlclose(handle);
        return 1;
    }

    printf("Plugin initialized successfully!\n");

    // Test other functions if they exist
    // Called the way plugin_driver.c calls it: through an int-returning pointer, 0 means started
    plugin_start_loop_func_t start_func = (plugin_start_loop_func_t)dlsym(handle, "start_loop");
    if (start_func) {
        printf("Found 'start_loop' function, calling it...\n");
        result = start_func();
        if (result != 0) {
            fprintf(stderr, "Plugin start_loop failed with code: %d\n", result);
            dlclose(handle);
            return 1;
        }
    } else {
        printf("'start_loop' function not found (optional)\n");
    }

    void (*stop_func)() = (void (*)())dlsym(handle, "stop_loop");
    if (stop_func) {
        printf("Found 'stop_loop' function, calling it...\n");
        stop_func();
    } else {
        printf("'stop_loop' function not found (optional)\n");
    }

    void (*cleanup_func)() = (void (*)())dlsym(handle, "cleanup");
    if (cleanup_func) {
        printf("Found 'cleanup' function, calling it...\n");
        cleanup_func();
    } else {
        printf("'cleanup' function not found (optional)\n");
    }

    // Close the plugin
    dlclose(handle);
    pthread_mutex_destroy(&test_mutex);

    printf("Plugin test completed successfully!\n");
    return 0;
}
