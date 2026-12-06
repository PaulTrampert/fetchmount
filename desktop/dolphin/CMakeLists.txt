# Dolphin plugins for fetchmount (PLAN.md §10.2): status badges and context
# menu actions; and fetchmount-places, which keeps each profile's folder in
# KDE's Places panel (places.h). Build and install:
#   cmake -B build -DCMAKE_INSTALL_PREFIX=/usr && cmake --build build && sudo cmake --install build
cmake_minimum_required(VERSION 3.20)
project(fetchmount-dolphin CXX)

find_package(ECM REQUIRED NO_MODULE)
set(CMAKE_MODULE_PATH ${ECM_MODULE_PATH})
# Qt first, then KDE_INSTALL_USE_QT_SYS_PATHS: the plugins go to Qt's own
# plugin directory (/usr/lib64/qt6/plugins on Fedora). Otherwise ECM puts
# them in ${prefix}/lib64/plugins, where Qt never looks (S0 report).
find_package(Qt6 REQUIRED COMPONENTS Core DBus Widgets Test)
set(KDE_INSTALL_USE_QT_SYS_PATHS ON CACHE BOOL "")
include(KDEInstallDirs)
include(KDECMakeSettings)
include(KDECompilerSettings NO_POLICY_SCOPE)
include(ECMAddTests)
find_package(KF6 REQUIRED COMPONENTS KIO Bookmarks CoreAddons I18n)

add_definitions(-DTRANSLATION_DOMAIN="fetchmount")
# What the plugins say they are (fetchmount.h, versionStamp): make
# install-dolphin passes the Makefile's VERSION and COMMIT.
set(FETCHMOUNT_VERSION "dev" CACHE STRING "the version the plugins are built as")
set(FETCHMOUNT_COMMIT "" CACHE STRING "the git short hash the plugins are built from")
add_compile_definitions(FETCHMOUNT_VERSION="${FETCHMOUNT_VERSION}" FETCHMOUNT_COMMIT="${FETCHMOUNT_COMMIT}")
# kcoreaddons_add_plugin needs it; KDECMakeSettings leaves it unset here.
set(CMAKE_LIBRARY_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/bin)

add_library(fetchmountoverlay MODULE overlay.cpp)
target_link_libraries(fetchmountoverlay KF6::KIOWidgets KF6::CoreAddons Qt6::DBus)
install(TARGETS fetchmountoverlay DESTINATION ${KDE_INSTALL_PLUGINDIR}/kf6/overlayicon)

kcoreaddons_add_plugin(fetchmountactions SOURCES actions.cpp INSTALL_NAMESPACE "kf6/kfileitemaction")
target_link_libraries(fetchmountactions KF6::KIOWidgets KF6::CoreAddons KF6::I18n Qt6::DBus Qt6::Widgets)

# In bin, on the PATH the daemon (a systemd user unit) and the CLI look
# it up on: its being installed is how they know the Dolphin side is.
add_executable(fetchmount-places places.cpp)
target_link_libraries(fetchmount-places KF6::KIOFileWidgets KF6::Bookmarks)
install(TARGETS fetchmount-places DESTINATION ${KDE_INSTALL_BINDIR})

if(BUILD_TESTING)
    ecm_add_test(fetchmount_test.cpp TEST_NAME fetchmount_test LINK_LIBRARIES Qt6::Test Qt6::DBus)
    ecm_add_test(places_test.cpp TEST_NAME places_test LINK_LIBRARIES Qt6::Test KF6::KIOFileWidgets KF6::Bookmarks)
endif()
