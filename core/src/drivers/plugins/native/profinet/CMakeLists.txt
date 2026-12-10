# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®
#
# PROFINET client plugin: relays process data between opennet and the image tables.

cmake_minimum_required(VERSION 3.10)
project(profinet_plugin C)

set(CMAKE_C_STANDARD 11)
set(CMAKE_C_STANDARD_REQUIRED ON)
set(CMAKE_POSITION_INDEPENDENT_CODE ON)

if(NOT DEFINED OPENPLC_ROOT)
    get_filename_component(OPENPLC_ROOT "${CMAKE_CURRENT_SOURCE_DIR}/../../../../../../" ABSOLUTE)
endif()

add_library(profinet_plugin SHARED
    ${CMAKE_CURRENT_SOURCE_DIR}/profinet_plugin.c
    ${CMAKE_CURRENT_SOURCE_DIR}/opennet_link.c
    ${CMAKE_CURRENT_SOURCE_DIR}/profinet_iomap.c
    ${OPENPLC_ROOT}/core/src/drivers/plugins/native/daemon_link/daemon_link.c
    ${OPENPLC_ROOT}/core/src/drivers/plugins/native/daemon_link/iec_io.c
    ${OPENPLC_ROOT}/core/src/drivers/plugins/native/daemon_link/dlink_relay.c
    ${OPENPLC_ROOT}/core/src/drivers/plugins/native/cjson/cJSON.c
    ${OPENPLC_ROOT}/core/src/drivers/plugins/native/plugin_logger.c
    # Exports set_image_sizes, which is how this plugin declares it
    # understands per-table image sizes. Without it the runtime keeps the
    # image square for every run this plugin is in.
    ${OPENPLC_ROOT}/core/src/drivers/plugins/native/plugin_image_sizes.c
)

target_include_directories(profinet_plugin PRIVATE
    ${CMAKE_CURRENT_SOURCE_DIR}
    ${OPENPLC_ROOT}/core/src/drivers/plugins/native/cjson
    ${OPENPLC_ROOT}/core/src/drivers
    ${OPENPLC_ROOT}/core/src/drivers/plugins/native
    ${OPENPLC_ROOT}/core/src/lib
)

target_compile_options(profinet_plugin PRIVATE -Wall -Wextra -Wno-unused-parameter)
target_link_libraries(profinet_plugin PRIVATE pthread)

# MSYS2/Cygwin: export the plugin entry points so dlsym() resolves them.
if(CMAKE_SYSTEM_NAME STREQUAL "MSYS" OR CMAKE_SYSTEM_NAME STREQUAL "CYGWIN")
    set_target_properties(profinet_plugin PROPERTIES LINK_FLAGS "-Wl,--export-all-symbols")
endif()

set_target_properties(profinet_plugin PROPERTIES
    LIBRARY_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/plugins
    PREFIX "lib"
    OUTPUT_NAME "profinet_plugin"
)
if(UNIX)
    set_target_properties(profinet_plugin PROPERTIES SUFFIX ".so")
endif()

install(TARGETS profinet_plugin
    LIBRARY DESTINATION lib/openplc/plugins
    RUNTIME DESTINATION lib/openplc/plugins
)
