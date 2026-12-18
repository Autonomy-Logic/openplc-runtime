// ============================================================================
// WARNING: KEEP THIS HEADER C++14-CLEAN (see iec_var.hpp for the full rationale).
// ----------------------------------------------------------------------------
// This header is included by strucpp's emitted code, which on some Arduino cores
// (mbed-based: Nano RP2040/33 BLE, Opta, GIGA, Portenta, Edge) is compiled under
// `-std=gnu++14`. Do NOT use C++17/20 features unguarded (no `if constexpr`, no
// `std::trait_v`, no inline variables, no <optional>/<variant>/<string_view>).
// `auto` return-type deduction and generic/`decltype` trailing returns are C++14
// and OK. The <mutex> include + all locks are `#ifdef STRUCPP_THREADED`, so the
// baremetal (Arduino) build never pulls them in. Codegen emits with_lock()
// lambdas with CONCRETE parameter types (not `auto*`) to stay portable.
// ============================================================================

/**
 * @file iec_global.hpp
 * @brief Shared-global wrapper (value + per-global mutex) for VAR_GLOBAL /
 *        VAR_EXTERNAL.
 *
 * A CONFIGURATION `VAR_GLOBAL` and a non-CONSTANT top-level `VAR_GLOBAL` are
 * each emitted as one file-scope `GlobalVar<V>` — the canonical storage
 * (`value`, the real IEC type, e.g. `IEC_BOOL` or a function-block type) with
 * that global's own mutex. A PROGRAM's `VAR_EXTERNAL` reference to a
 * configuration global is a plain `GlobalVar<V>*` pointing at that object; other
 * bodies reach the object itself. There is exactly one mutex per global (it
 * lives on the canonical); locking "through the external pointer" locks the
 * shared canonical.
 *
 *   - NON-THREADED (baremetal / single task): the mutex and locks compile out;
 *     accesses go straight to `value`. Zero overhead.
 *
 *   - STRUCPP_THREADED (openplc-runtime v4): every access (read / write / field
 *     / FB call / method call) is serialized on the global's own mutex and held
 *     for that access only. Contract: per-access validity (no torn read/write);
 *     conflicts resolve last-writer-in-time. Data-agnostic — scalars, structs,
 *     arrays, and FB instances all work, and different-field writes from
 *     different tasks all survive because they mutate the one shared object.
 *     A call on an FB instance holds the lock while the block's body runs, so
 *     the globals that body reaches are locked inside it; the compiler rejects
 *     calls that could lock two globals in opposite orders. The mutex uses
 *     priority inheritance where the platform supports it (GlobalMutex).
 *
 * read() returns the real IEC value type — `V` itself, i.e. `IECVar<T>`, NOT the
 * underlying `T`. That matters for deduction: the constrained std-lib templates
 * take one shared parameter for both operands (`template<typename T> T ADD(T, T)`),
 * and locals, literals and composite-global fields all present as `IECVar<T>`.
 * Returning `T` here would make a scalar global the one operand kind that differs,
 * and `ADD(aGlobal, aLocal)` would fail to deduce — implicit conversions are not
 * considered during template argument deduction, so `operator T()` cannot rescue it.
 * Forcing is preserved: the copy handed back is built through the canonical's
 * get(), so it carries the effective forced value (with the force flag cleared, as
 * a detached snapshot should); located globals additionally honor the image
 * forced-slot bitmap.
 */
#ifndef STRUCPP_IEC_GLOBAL_HPP
#define STRUCPP_IEC_GLOBAL_HPP

#include "iec_var.hpp"

#ifdef STRUCPP_THREADED
#include <mutex>
#if defined(__unix__) || defined(__APPLE__)
#include <unistd.h>
#endif
#if (defined(_POSIX_THREAD_PRIO_INHERIT) && _POSIX_THREAD_PRIO_INHERIT > 0) || defined(__APPLE__)
#include <pthread.h>
#include <cstdlib>
#include <system_error>
#define STRUCPP_GLOBAL_PRIO_INHERIT 1
#endif
#endif

namespace strucpp {

#ifdef STRUCPP_THREADED
#ifdef STRUCPP_GLOBAL_PRIO_INHERIT
/**
 * Mutex of a shared global. Uses PTHREAD_PRIO_INHERIT where the platform supports it, so a
 * low-priority task holding the lock runs at the priority of the highest task waiting for it;
 * falls back to a default pthread mutex when the protocol is rejected at run time.
 */
class GlobalMutex {
   public:
    GlobalMutex() {
        pthread_mutexattr_t attr;
        if (pthread_mutexattr_init(&attr) == 0) {
            if (pthread_mutexattr_setprotocol(&attr, PTHREAD_PRIO_INHERIT) == 0 &&
                pthread_mutex_init(&mtx_, &attr) == 0) {
                inherits_ = true;
            }
            pthread_mutexattr_destroy(&attr);
        }
        if (!inherits_ && pthread_mutex_init(&mtx_, nullptr) != 0) std::abort();
    }
    ~GlobalMutex() { pthread_mutex_destroy(&mtx_); }
    GlobalMutex(const GlobalMutex&) = delete;
    GlobalMutex& operator=(const GlobalMutex&) = delete;

    void lock() {
        const int rc = pthread_mutex_lock(&mtx_);
        if (rc != 0) throw std::system_error(rc, std::system_category(), "GlobalMutex::lock");
    }
    void unlock() { pthread_mutex_unlock(&mtx_); }
    /** True when the mutex uses priority inheritance. */
    bool inherits_priority() const { return inherits_; }

   private:
    pthread_mutex_t mtx_;
    bool inherits_ = false;
};
#else
/** Mutex of a shared global on a platform without priority inheritance. */
class GlobalMutex : public std::mutex {
   public:
    /** True when the mutex uses priority inheritance. */
    bool inherits_priority() const { return false; }
};
#endif
#endif

template <typename V>
class GlobalVar {
   public:
    /** Canonical storage — the real IEC value/instance. Public so the located
     *  binding and debug exports can reach it (e.g. `g.value.raw_ptr()`), and so
     *  with_lock() can hand out a pointer to it. */
    V value;

    GlobalVar() = default;
    /** Forward an initial value to the underlying IEC type. */
    template <typename T>
    explicit GlobalVar(T init) : value(init) {}

    // Non-copyable / non-movable: the mutex is; and a canonical global is a
    // fixed configuration member that nothing copies.
    GlobalVar(const GlobalVar&) = delete;
    GlobalVar& operator=(const GlobalVar&) = delete;

    /** Scalar read: returns the real IEC value type (forcing-aware),
     *  deduction-friendly. Only instantiated for scalar globals (codegen uses
     *  with_lock() for structs / arrays / FB instances).
     *
     *  The return type is spelled `V` rather than `auto` on purpose: `auto` let
     *  this silently return the underlying scalar, which is what broke deduction
     *  for every mixed global/local operand pair (see the header note above).
     *
     *  The copy is constructed while `lg` is still in scope, so the snapshot is
     *  taken atomically exactly as a `value.get()` would have been — same single
     *  lock acquisition, same hold duration. */
    V read() const {
#ifdef STRUCPP_THREADED
        std::lock_guard<GlobalMutex> lg(mtx_);
#endif
        return value;
    }

    /** Scalar write (forcing-aware via set()). */
    template <typename T>
    void write(T v) {
#ifdef STRUCPP_THREADED
        std::lock_guard<GlobalMutex> lg(mtx_);
#endif
        value.set(v);
    }

    /** Locked direct access to the canonical, for field / array-element
     *  reads-writes and function-block calls: `f` receives `V*` (a pointer to
     *  `value`) and runs under the global's lock. Returns whatever `f` returns
     *  (a field's real type on reads → deduction-friendly). */
    template <typename F>
    auto with_lock(F&& f) -> decltype(f(static_cast<V*>(nullptr))) {
#ifdef STRUCPP_THREADED
        std::lock_guard<GlobalMutex> lg(mtx_);
#endif
        return f(&value);
    }

#ifdef STRUCPP_THREADED
   private:
    mutable GlobalMutex mtx_;
#endif
};

}  // namespace strucpp

#endif  // STRUCPP_IEC_GLOBAL_HPP
